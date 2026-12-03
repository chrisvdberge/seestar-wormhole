package browse

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"time"
	"unicode/utf8"

	"github.com/zmerlynn/seestar-wormhole/internal/copy/engine"
	"github.com/zmerlynn/seestar-wormhole/internal/copy/plan"
	"github.com/zmerlynn/seestar-wormhole/internal/copy/remote"
	"github.com/zmerlynn/seestar-wormhole/internal/copy/state"
	"github.com/zmerlynn/seestar-wormhole/internal/diagnostic"
	"github.com/zmerlynn/seestar-wormhole/internal/icon"
	"github.com/zmerlynn/seestar-wormhole/internal/localhttp"
)

//go:embed web/*
var assets embed.FS

// Config is what the handler serves.
type Config struct {
	Addr     netip.AddrPort                          // the listener's address, with its real port
	Endpoint string                                  // shown in the page header
	Sessions *Sessions                               // the shared SMB session
	Records  func() (map[string]state.Record, error) // a destination's state; nil for no statuses
	Selector engine.Selector                         // with statuses, what shows as left out
	Log      *slog.Logger
	// InApp serves the page for the app, which shows it in a frame of its
	// own origin and has its own header: the page may be
	// framed by that origin only, hides its header, and its error hint
	// does not say to reload a page the user cannot see.
	InApp bool
	// Reporter gets each request's outcome: a records or read failure, a
	// listing answered, which clears both, or a file served. A request
	// whose session couldn't be had reports nothing; the pool reports
	// its dial. Sessions should be built with the same one.
	Reporter
}

// static are the page's files, by route.
var static = map[string]struct{ file, typ string }{
	"/":          {"web/index.html", "text/html; charset=utf-8"},
	"/app.js":    {"web/app.js", "text/javascript; charset=utf-8"},
	"/style.css": {"web/style.css", "text/css; charset=utf-8"},
	"/icon.svg":  {"", "image/svg+xml"}, // the app's icon
}

// Handler is the browse page and its API.
type Handler struct {
	cfg   Config
	picks *picks // the selections /api/select keeps for /zip
}

// NewHandler returns the browse page and its API. It answers GET and HEAD
// only, but for /api/select's POST of a selection from the page itself, refuses a Host that is not an IP literal for cfg.Addr and any
// cross-site request, and touches neither the state nor the device until a
// request has passed every check.
func NewHandler(cfg Config) *Handler { return &Handler{cfg: cfg, picks: newPicks()} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.serve(w, r, false) }

// Saving is a download that [Handler.Download] leaves to its caller.
type Saving struct {
	// Paths are the share paths to save: one for a /file request, and
	// for a /zip request each file asked for, all in one folder, in the
	// order asked, without repeats.
	Paths []string
	// Many is a /zip request's: the files are saved together. Its
	// selection is used up, so a caller that leaves the saving to the
	// browser answers it with [Handler.ServeZip].
	Many bool
	Dir  string // a /zip request's folder, "" for the share's root
}

// Download serves r as ServeHTTP does, except a /file request with
// download=1, or a /zip request, that passes every check: that GET it
// leaves unanswered and returns what it asks to save and true, so the
// caller can save the files itself. A refused request gets ServeHTTP's
// answer.
func (h *Handler) Download(w http.ResponseWriter, r *http.Request) (Saving, bool) {
	return h.serve(w, r, true)
}

// The page's title on its own, and as one of the app's tabs.
const (
	standaloneTitle = "<title>Browse telescope files</title>"
	inAppTitle      = "<title>Browse — seestar-wormhole</title>"
)

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, intercept bool) (Saving, bool) {
	hd := w.Header()
	localhttp.SetHeaders(hd, !h.cfg.InApp)
	if r.URL.Path == "/file" || r.URL.Path == "/zip" {
		hd.Set("Content-Security-Policy", hd.Get("Content-Security-Policy")+"; sandbox")
	}
	reject := func(code int) { http.Error(w, "Request rejected", code) }
	if !h.hostAllowed(r.Host) {
		reject(http.StatusForbidden)
		return Saving{}, false
	}
	if r.URL.Path == "/api/select" {
		h.selectFiles(w, r)
		return Saving{}, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hd.Set("Allow", "GET, HEAD")
		reject(http.StatusMethodNotAllowed)
		return Saving{}, false
	}
	asset, isStatic := static[r.URL.Path]
	if !isStatic && r.URL.Path != "/api/list" && r.URL.Path != "/file" && r.URL.Path != "/zip" {
		http.Error(w, "Not found", http.StatusNotFound)
		return Saving{}, false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		reject(http.StatusForbidden)
		return Saving{}, false
	}
	if isStatic {
		b, err := icon.SVG, error(nil)
		if asset.file != "" {
			b, err = assets.ReadFile(asset.file)
		}
		if err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return Saving{}, false
		}
		if h.cfg.InApp && asset.file == "web/index.html" {
			b = bytes.Replace(b, []byte(`<html lang="en">`), []byte(`<html lang="en" class="in-app">`), 1)
			b = bytes.Replace(b, []byte(standaloneTitle), []byte(inAppTitle), 1)
		}
		hd.Set("Content-Type", asset.typ)
		w.Write(b)
		return Saving{}, false
	}
	list, many := r.URL.Path == "/api/list", r.URL.Path == "/zip"
	fail := h.fileError
	if list {
		fail = h.listError
	}
	if many && r.Method != http.MethodGet {
		// A HEAD would read every file only to send none of it.
		hd.Set("Allow", "GET")
		reject(http.StatusMethodNotAllowed)
		return Saving{}, false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil {
		for _, v := range q {
			if len(v) > 1 {
				err = errors.New("repeated parameter")
			}
		}
	}
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_query", "The request's query is malformed.")
		return Saving{}, false
	}
	if many {
		pk, ok := h.picks.take(q.Get("id"))
		if !ok {
			fail(w, http.StatusNotFound, "expired", "This selection has expired. Select Download again.")
			return Saving{}, false
		}
		saving := Saving{Paths: pk.paths, Many: true, Dir: pk.dir}
		if intercept {
			return saving, true
		}
		h.ServeZip(w, r, saving)
		return Saving{}, false
	}
	p := q.Get("path")
	root := list && p == "" // the share root, which only a listing names
	if !utf8.ValidString(p) || !(root || remote.ValidPath(p)) {
		fail(w, http.StatusBadRequest, "bad_path", "The path is not a valid share path.")
		return Saving{}, false
	}
	if list {
		dir := p
		if root {
			dir = "."
		}
		h.list(w, r, p, dir)
	} else if download := q.Get("download") == "1"; intercept && download && r.Method == http.MethodGet {
		return Saving{Paths: []string{p}}, true
	} else {
		h.file(w, r, p, download)
	}
	return Saving{}, false
}

// hostAllowed is the Host check. A Host without a port means port 80. For a
// specific address the Host must be exactly that address; for a wildcard,
// any IP literal with the listener's port. A host name is always refused.
func (h *Handler) hostAllowed(host string) bool {
	if _, err := netip.ParseAddrPort(host); err != nil {
		host += ":80"
	}
	if !h.cfg.Addr.Addr().IsUnspecified() {
		return host == h.cfg.Addr.String()
	}
	ap, err := netip.ParseAddrPort(host)
	return err == nil && ap.Port() == h.cfg.Addr.Port()
}

// statusLeftOut is the status, beside plan's, of an entry the selection
// leaves out.
const statusLeftOut = "left out"

// The JSON of /api/list.
type listing struct {
	Path     string `json:"path"`
	Endpoint string `json:"endpoint"`
	Statuses bool   `json:"statuses"`
	Entries  []item `json:"entries"`
}

type item struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Size   *int64 `json:"size,omitempty"`
	MTime  string `json:"mtime"`
	Status string `json:"status,omitempty"`
	Thumb  string `json:"thumb,omitempty"`
	View   string `json:"view,omitempty"` // the page's viewer: viewKind
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request, shown, dir string) {
	var records map[string]state.Record
	if h.cfg.Records != nil {
		var err error
		if records, err = h.cfg.Records(); err != nil {
			h.cfg.Log.Warn("request failed", h.keys(diagnostic.OpRecords, err, "path", shown)...)
			h.cfg.send(diagnostic.OpRecords, err, r.Context().Err() != nil, h.cfg.seq())
			h.listError(w, http.StatusInternalServerError, "state", err.Error())
			return
		}
	}
	lease, err := h.cfg.Sessions.Get(r.Context())
	if err != nil {
		h.deviceError(w, r, shown, err, h.listError, false)
		return
	}
	defer lease.Release()
	entries, err := lease.Session().ReadDir(lease.Context(), dir)
	if err != nil {
		lease.Fail(err)
		h.deviceError(w, r, shown, err, h.listError, true)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	var files []string
	for _, e := range entries {
		if e.Kind == remote.Regular {
			files = append(files, path.Base(e.Path))
		}
	}
	t := newThumbs(files)
	out := listing{Path: shown, Endpoint: h.cfg.Endpoint, Statuses: records != nil, Entries: make([]item, 0, len(entries))}
	for _, e := range entries {
		it := item{Path: e.Path, MTime: e.ModTime.UTC().Format(time.RFC3339Nano)}
		switch e.Kind {
		case remote.Dir:
			it.Type = "dir"
		case remote.Regular:
			name := path.Base(e.Path)
			it.Type, it.Size, it.View = "file", &e.Size, viewKind(name)
			if th := t.For(name); th != "" {
				it.Thumb = path.Join(path.Dir(e.Path), th)
			}
			if records != nil {
				rec, ok := records[e.Path]
				it.Status = plan.FileStatus(plan.Entry{Path: e.Path, Size: e.Size, ModTime: e.ModTime, Regular: true},
					plan.Recorded{Size: rec.Size, ModTime: rec.MTime}, ok)
			}
		default:
			continue
		}
		if records != nil && h.cfg.Selector.LeavesOut(e.Path, e.Kind == remote.Dir) {
			it.Status = statusLeftOut
		}
		out.Entries = append(out.Entries, it)
	}
	// A listing answered reads both the telescope and the history.
	seq := h.cfg.seq()
	h.cfg.send(diagnostic.OpRead, nil, false, seq)
	h.cfg.send(diagnostic.OpRecords, nil, false, seq)
	localhttp.Respond(w, http.StatusOK, out)
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request, p string, download bool) {
	lease, err := h.cfg.Sessions.Get(r.Context())
	if err != nil {
		h.deviceError(w, r, p, err, h.fileError, false)
		return
	}
	defer lease.Release()
	f, err := lease.Session().Open(lease.Context(), p)
	if err != nil {
		lease.Fail(err)
		h.deviceError(w, r, p, err, h.fileError, true)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		lease.Fail(err)
		h.deviceError(w, r, p, err, h.fileError, true)
		return
	}
	if info.IsDir() {
		h.fileError(w, http.StatusBadRequest, "not_a_file", "The path is a folder.")
		return
	}
	rs := newFileReader(r.Context(), f, info.Size(), lease.Fail, h.cfg.Log)
	name := path.Base(p)
	w.Header().Set("Content-Type", contentType(name))
	w.Header().Set("Content-Disposition", disposition(name, download))
	http.ServeContent(w, r, "", info.ModTime(), rs)
	// A multipart response's producer may still be in a Read. Wait for it
	// before the file closes and the lease, with its grace, is released.
	failed := rs.stop()
	if failed != nil && r.Context().Err() == nil {
		h.cfg.Log.Warn("request failed", h.keys(diagnostic.OpRead, failed, "path", p)...)
	}
	h.cfg.send(diagnostic.OpRead, failed, failed != nil && r.Context().Err() != nil, h.cfg.seq())
}

// keys are a request failed line's: the classified source, op, phase and
// reason, then the rest, then the error.
func (h *Handler) keys(op string, err error, rest ...any) []any {
	return append(append(diagnostic.OpKeys(diagnostic.SourceBrowse, op, err), rest...), "error", err)
}

// deviceError answers a failed Get or SMB call: 404 for a missing path, 400
// for a path of the wrong kind, and 502 for anything else, which is logged
// unless the client has gone away. A failed SMB call, read, also reports
// a read failure; a failed Get's dial is the pool's to report.
func (h *Handler) deviceError(w http.ResponseWriter, r *http.Request, p string, err error,
	fail func(http.ResponseWriter, int, string, string), read bool) {
	switch {
	case r.Context().Err() != nil:
		return
	case errors.Is(err, fs.ErrNotExist):
		fail(w, http.StatusNotFound, "not_found", "Not found on the device.")
	case errors.Is(err, remote.ErrNotDir):
		fail(w, http.StatusBadRequest, "not_a_folder", "The path is not a folder.")
	default:
		h.cfg.Log.Warn("request failed", h.keys(diagnostic.OpRead, err, "path", p)...)
		if read {
			h.cfg.send(diagnostic.OpRead, err, false, h.cfg.seq())
		}
		fail(w, http.StatusBadGateway, "device", diagnostic.Clip(err.Error(), diagnostic.MaxValue))
	}
}

// listError answers an /api/list request with a JSON error.
func (h *Handler) listError(w http.ResponseWriter, status int, code, message string) {
	localhttp.Respond(w, status, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{code, message})
}

// fileError answers a /file request with plain text.
func (h *Handler) fileError(w http.ResponseWriter, status int, _, message string) {
	http.Error(w, message, status)
}
