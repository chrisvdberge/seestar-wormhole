package browse

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zmerlynn/seestar-wormhole/internal/copy/remote"
	"github.com/zmerlynn/seestar-wormhole/internal/diagnostic"
	"github.com/zmerlynn/seestar-wormhole/internal/localhttp"
)

// MaxZipFiles bounds the files one selection may name. The page refuses
// a larger selection before asking.
const MaxZipFiles = 5000

// Bounds of the selections kept for /zip: how long one waits for its
// download, how many wait at once, and the size of /api/select's body.
const (
	pickLife  = 2 * time.Minute
	maxPicks  = 16
	maxSelect = 4 << 20
)

// selection is /api/select's body: dir, a folder ("" for the share's
// root), and the names of files in it.
type selection struct {
	Dir   string   `json:"dir"`
	Names []string `json:"names"`
}

// selectFiles answers /api/select: a POST of a selection, from this page
// only, that it checks and keeps for one /zip download, which names it by
// the id it answers with. Downloading through a GET lets the browser, or
// the app, save the archive as it streams; the names would not fit in
// its URL.
func (h *Handler) selectFiles(w http.ResponseWriter, r *http.Request) {
	reject := func(code int) { http.Error(w, "Request rejected", code) }
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reject(http.StatusMethodNotAllowed)
		return
	}
	// A cross-site page can't send this type without a preflight, which
	// is refused; Fetch Metadata and Origin, when sent, must be this page's.
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	site, origin := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Origin")
	if mt != "application/json" || site != "" && site != "same-origin" || origin != "" && origin != "http://"+r.Host {
		reject(http.StatusForbidden)
		return
	}
	var in selection
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxSelect), &in); err != nil {
		h.listError(w, http.StatusBadRequest, "bad_query", "The selection is malformed.")
		return
	}
	paths, ok := selectedPaths(in.Dir, in.Names)
	if !ok {
		h.listError(w, http.StatusBadRequest, "bad_path", "The folder or a file name is not valid, or more than "+strconv.Itoa(MaxZipFiles)+" files were selected.")
		return
	}
	localhttp.Respond(w, http.StatusOK, struct {
		ID string `json:"id"`
	}{h.picks.put(pick{dir: in.Dir, paths: paths})})
}

// selectedPaths checks a selection of names in folder dir and returns the
// files' share paths, in the order named, each once, or false if any is
// not valid.
func selectedPaths(dir string, names []string) ([]string, bool) {
	if len(names) == 0 || len(names) > MaxZipFiles || !utf8.ValidString(dir) || dir != "" && !remote.ValidPath(dir) {
		return nil, false
	}
	seen := make(map[string]bool, len(names))
	paths := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.Contains(n, "/") || !utf8.ValidString(n) {
			return nil, false
		}
		p := n
		if dir != "" {
			p = dir + "/" + n
		}
		if !remote.ValidPath(p) {
			return nil, false
		}
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths, true
}

// A pick is a selection kept for its download.
type pick struct {
	dir   string
	paths []string
	until time.Time
}

// picks are the selections waiting for their download, by id.
type picks struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]pick
}

func newPicks() *picks { return &picks{now: time.Now, m: map[string]pick{}} }

// put keeps p for pickLife and returns its id. It forgets expired picks
// and, past maxPicks, the one that expires first.
func (ps *picks) put(p pick) string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	now := ps.now()
	for id, old := range ps.m {
		if !now.Before(old.until) {
			delete(ps.m, id)
		}
	}
	for len(ps.m) >= maxPicks {
		first := ""
		for id, old := range ps.m {
			if first == "" || old.until.Before(ps.m[first].until) {
				first = id
			}
		}
		delete(ps.m, first)
	}
	id := rand.Text()
	p.until = now.Add(pickLife)
	ps.m[id] = p
	return id
}

// take returns the pick named id and forgets it: each is downloaded once.
func (ps *picks) take(id string) (pick, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	p, ok := ps.m[id]
	delete(ps.m, id)
	if !ok || !ps.now().Before(p.until) {
		return pick{}, false
	}
	return p, true
}

// zipName is the name a /zip response is saved as: its folder's own name,
// or the share's for its root.
func zipName(dir string) string {
	if dir == "" {
		return "Seestar files.zip"
	}
	return path.Base(dir) + ".zip"
}

// ServeZip answers a /zip request with one zip archive of saving's files,
// the files of one folder, each stored as it is (most are compressed images or FITS
// files that deflate gains little on) under its own name, with its
// modification time. The archive is streamed as each file is read, so a
// failure once the first file has begun can no longer change the status:
// the response is then cut off, so the browser fails the download rather
// than saving a short archive that looks whole.
//
// It answers a /zip request that [Handler.Download] returned as saving.
func (h *Handler) ServeZip(w http.ResponseWriter, r *http.Request, saving Saving) {
	dir, paths := saving.Dir, saving.Paths
	lease, err := h.cfg.Sessions.Get(r.Context())
	if err != nil {
		h.deviceError(w, r, dir, err, h.fileError, false)
		return
	}
	defer lease.Release()
	var zw *zip.Writer
	for i, p := range paths {
		f, info, err := openFile(lease, p)
		if err != nil && i == 0 {
			// Nothing is sent yet, so the error has its own status.
			if errors.Is(err, errIsFolder) {
				h.fileError(w, http.StatusBadRequest, "not_a_file", "The path is a folder.")
			} else {
				h.deviceError(w, r, p, err, h.fileError, true)
			}
			return
		}
		if err != nil {
			h.zipFailed(r, p, err)
		}
		if i == 0 {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": zipName(dir)}))
			zw = zip.NewWriter(w)
		}
		err = zipFile(r.Context(), lease, zw, f, info, p)
		f.Close()
		if err != nil {
			h.zipFailed(r, p, err)
		}
	}
	if err := zw.Close(); err != nil {
		h.zipFailed(r, dir, err)
	}
	h.cfg.send(diagnostic.OpRead, nil, false, h.cfg.seq())
}

// errIsFolder is a /zip request's name of a folder.
var errIsFolder = errors.New("it is a folder on the device")

// openFile opens the device's regular file p, which the caller closes.
func openFile(lease *Lease, p string) (remote.File, fs.FileInfo, error) {
	f, err := lease.Session().Open(lease.Context(), p)
	if err != nil {
		lease.Fail(err)
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		lease.Fail(err)
	} else if info.IsDir() {
		err = errIsFolder
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// zipFailed ends a /zip response that has begun: it logs and reports the
// failure, unless the client has gone away, then cuts the response off.
func (h *Handler) zipFailed(r *http.Request, p string, err error) {
	gone := r.Context().Err() != nil
	if !gone {
		h.cfg.Log.Warn("request failed", h.keys(diagnostic.OpRead, err, "path", p)...)
	}
	h.cfg.send(diagnostic.OpRead, err, gone, h.cfg.seq())
	panic(http.ErrAbortHandler)
}

// zipFile adds the open device file f, at share path p, to zw. It checks
// that every byte the device listed arrived, as a save does.
func zipFile(ctx context.Context, lease *Lease, zw *zip.Writer, f remote.File, info fs.FileInfo, p string) error {
	hdr := &zip.FileHeader{Name: path.Base(p), Method: zip.Store, Modified: info.ModTime()}
	hdr.SetMode(0o644)
	out, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	size := info.Size()
	n, err := io.CopyBuffer(out, &saveReader{ctx: ctx, f: f, fail: lease.Fail}, make([]byte, max(min(size, maxBuffer), 512)))
	switch {
	case err != nil:
		return err
	case n < size:
		return &remote.ShortError{Got: n, Size: size}
	case n > size:
		return errLonger
	}
	return nil
}
