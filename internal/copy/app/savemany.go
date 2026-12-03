package app

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"

	"github.com/zmerlynn/seestar-wormhole/internal/copy/browse"
	"github.com/zmerlynn/seestar-wormhole/internal/diagnostic"
)

// saveFiles saves the device's files at paths, which Browse asked for
// together, with the window's folder picker: each goes into the folder
// chosen under its own name, as [server.saveFile] saves one, through one
// lease. A file already there is left as it is and skipped, since no
// dialog asked whether to replace it. The first failure stops the rest.
// It answers 204 and tells the window how it went with one alert.
func (s *server) saveFiles(w http.ResponseWriter, r *http.Request, sessions *browse.Sessions, paths []string) {
	s.mu.Lock()
	t := s.current()
	from := saveFrom{t.Telescope, s.folderAt(t)}
	s.mu.Unlock()
	var dir, alert, failed string
	saved, skipped := 0, 0
	lease, err := sessions.Get(r.Context())
	if err == nil {
		defer lease.Release()
		dir, err = s.native.ChooseFolder("")
	}
	if err == nil && dir != "" {
		for _, p := range paths {
			dst := filepath.Join(dir, path.Base(p))
			if _, serr := os.Lstat(dst); serr == nil {
				skipped++
				continue
			} else if !errors.Is(serr, fs.ErrNotExist) {
				err, failed = serr, p
				break
			}
			if alert, err = s.saveTo(r.Context(), lease, from, p, dst); err != nil {
				failed = p
				break
			}
			saved++
		}
		if saved > 0 {
			s.log.Info("files saved", "count", saved, "skipped", skipped)
		}
	}
	// A Cancel, which answers "", and a request gone away are neither a
	// failure nor a success.
	s.rep.send(Outcome{
		Source: diagnostic.SourceBrowse, Op: diagnostic.OpSaveFile, Err: classified(err),
		Canceled: err == nil && dir == "" || err != nil && r.Context().Err() != nil, Seq: s.rep.next(),
	})
	var msg string
	switch {
	case err != nil && r.Context().Err() != nil:
	case err != nil:
		s.log.Warn("save failed", "path", failed, "err", err)
		if alert == "" {
			alert = "Couldn't save " + path.Base(failed) + ": " + reason(err) + "."
		}
		msg = alert + " " + savedCount(saved, skipped) + " Select the files again to save the rest."
		if failed == "" {
			msg = "Couldn't save the files: " + reason(err) + ". Try saving them again."
		}
	case dir != "":
		msg = savedCount(saved, skipped) + " Folder: " + dir
	}
	if msg != "" && s.native.Alert != nil {
		s.native.Alert(msg)
	}
	w.WriteHeader(http.StatusNoContent)
}

// savedCount says how many files were saved and skipped.
func savedCount(saved, skipped int) string {
	files := func(n int) string {
		if n == 1 {
			return "1 file"
		}
		return strconv.Itoa(n) + " files"
	}
	msg := "Saved " + files(saved) + "."
	if skipped > 0 {
		msg += " Skipped " + files(skipped) + " already in the folder."
	}
	return msg
}
