package browse

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// postSelect posts body to /api/select. headers are name and value pairs
// that replace the defaults, a JSON type and this page's Origin.
func (e *env) postSelect(body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/select", strings.NewReader(body))
	r.Host = e.addr.String()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "http://"+e.addr.String())
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// pick selects names in dir and returns the selection's id.
func (e *env) pick(t *testing.T, dir string, names ...string) string {
	t.Helper()
	b, _ := json.Marshal(selection{Dir: dir, Names: names})
	w := e.postSelect(string(b))
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil || out.ID == "" {
		t.Fatalf("select %q %q = %d %s", dir, names, w.Code, w.Body)
	}
	return out.ID
}

// readZip reads an archive's entries and their contents, in order.
func readZip(t *testing.T, b []byte) ([]*zip.File, []string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("not a zip archive: %v", err)
	}
	var data []string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		d, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		data = append(data, string(d))
	}
	return zr.File, data
}

func TestZip(t *testing.T) {
	e := newEnv(t, envOptions{})
	id := e.pick(t, "MyWorks/M 31", "X.jpg", "X.fit", "X.jpg")
	w := e.serve("GET", "/zip?id="+id)
	h := w.Header()
	if w.Code != 200 || h.Get("Content-Type") != "application/zip" || h.Get("Content-Disposition") != `attachment; filename="M 31.zip"` ||
		h.Get("Content-Security-Policy") != csp+"; sandbox" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("zip = %d, headers %v", w.Code, h)
	}
	files, data := readZip(t, w.Body.Bytes())
	if len(files) != 2 || files[0].Name != "X.jpg" || data[0] != "jpeg" || files[1].Name != "X.fit" || data[1] != string(fitData) {
		t.Fatalf("archive holds %d files: %v", len(files), files)
	}
	for _, f := range files {
		// Zip keeps local times to two seconds, and an extended UTC
		// time to the second.
		if f.Method != zip.Store || f.Modified.Sub(t0).Abs() > time.Second {
			t.Errorf("%s: method %d, modified %v", f.Name, f.Method, f.Modified)
		}
	}
	// A selection is downloaded once.
	if w := e.serve("GET", "/zip?id="+id); w.Code != http.StatusNotFound || w.Header().Get("Content-Type") == "application/zip" {
		t.Errorf("second download = %d %v", w.Code, w.Header())
	}
	// The share's root is named for the share.
	e2 := newEnv(t, envOptions{extra: fstest.MapFS{"top.txt": {Data: []byte("top"), ModTime: t0}}})
	if w := e2.serve("GET", "/zip?id="+e2.pick(t, "", "top.txt")); w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="Seestar files.zip"` {
		t.Errorf("root zip = %d, %v", w.Code, w.Header())
	}
}

func TestSelectRefused(t *testing.T) {
	e := newEnv(t, envOptions{})
	many := make([]string, MaxZipFiles+1)
	for i := range many {
		many[i] = "f" + strings.Repeat("x", i%7) + string(rune('a'+i%26))
	}
	manyJSON, _ := json.Marshal(selection{Dir: "MyWorks", Names: many})
	for _, tt := range []struct {
		name, body string
		headers    []string
		code       int
	}{
		{"no names", `{"dir":"MyWorks","names":[]}`, nil, 400},
		{"too many", string(manyJSON), nil, 400},
		{"dot", `{"dir":"MyWorks","names":["."]}`, nil, 400},
		{"dot dot", `{"dir":"MyWorks","names":[".."]}`, nil, 400},
		{"slash", `{"dir":"MyWorks","names":["a/b"]}`, nil, 400},
		{"backslash", `{"dir":"MyWorks","names":["a\\b"]}`, nil, 400},
		{"absolute folder", `{"dir":"/MyWorks","names":["X.jpg"]}`, nil, 400},
		{"parent folder", `{"dir":"../MyWorks","names":["X.jpg"]}`, nil, 400},
		{"not JSON", `dir=MyWorks`, nil, 400},
		{"form type", `{"dir":"MyWorks","names":["X.jpg"]}`, []string{"Content-Type", "application/x-www-form-urlencoded"}, 403},
		{"text type", `{"dir":"MyWorks","names":["X.jpg"]}`, []string{"Content-Type", "text/plain"}, 403},
		{"cross-site", `{"dir":"MyWorks","names":["X.jpg"]}`, []string{"Sec-Fetch-Site", "cross-site"}, 403},
		{"other origin", `{"dir":"MyWorks","names":["X.jpg"]}`, []string{"Origin", "http://127.0.0.1:1"}, 403},
		{"other host", `{"dir":"MyWorks","names":["X.jpg"]}`, []string{"Origin", "http://localhost:53817"}, 403},
	} {
		w := e.postSelect(tt.body, tt.headers...)
		if w.Code != tt.code || strings.Contains(w.Body.String(), `"id"`) {
			t.Errorf("%s = %d %s, want %d", tt.name, w.Code, w.Body, tt.code)
		}
	}
	for _, method := range []string{"GET", "PUT"} {
		r := httptest.NewRequest(method, "/api/select", nil)
		r.Host = e.addr.String()
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
			t.Errorf("%s = %d, Allow %q", method, w.Code, w.Header().Get("Allow"))
		}
	}
	// POST is /api/select's only.
	if w := e.serve("POST", "/zip?id=x"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /zip = %d", w.Code)
	}
	if d := e.d.dials(); d != 0 {
		t.Errorf("refused requests dialed %d times", d)
	}
}

func TestZipBeforeArchive(t *testing.T) {
	e := newEnv(t, envOptions{})
	// A missing first file, or a folder, is answered before the archive
	// begins, with its own status.
	for _, tt := range []struct {
		names []string
		code  int
	}{{[]string{"gone.fit", "X.jpg"}, 404}, {[]string{"sub", "X.jpg"}, 400}} {
		w := e.serve("GET", "/zip?id="+e.pick(t, "MyWorks/M 31", tt.names...))
		if w.Code != tt.code || w.Header().Get("Content-Type") == "application/zip" || w.Header().Get("Content-Disposition") != "" {
			t.Errorf("%q = %d %v", tt.names, w.Code, w.Header())
		}
	}
	if w := e.serve("HEAD", "/zip?id="+e.pick(t, "MyWorks/M 31", "X.jpg")); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
		t.Errorf("HEAD = %d, Allow %q", w.Code, w.Header().Get("Allow"))
	}
}

func TestPicksExpire(t *testing.T) {
	ps := newPicks()
	now := time.Unix(1e9, 0)
	ps.now = func() time.Time { return now }
	first := ps.put(pick{dir: "a"})
	late := ps.put(pick{dir: "b"})
	now = now.Add(pickLife)
	if _, ok := ps.take(late); ok {
		t.Error("an expired pick was taken")
	}
	ids := []string{}
	for range maxPicks + 1 {
		ids = append(ids, ps.put(pick{dir: "c"}))
		now = now.Add(time.Second)
	}
	if len(ps.m) != maxPicks {
		t.Errorf("%d picks kept, want %d", len(ps.m), maxPicks)
	}
	if _, ok := ps.m[first]; ok {
		t.Error("an expired pick was kept")
	}
	if _, ok := ps.take(ids[0]); ok {
		t.Error("the oldest pick past the bound was kept")
	}
	if p, ok := ps.take(ids[maxPicks]); !ok || p.dir != "c" {
		t.Errorf("newest pick = %v, %v", p, ok)
	}
}

// TestZipCutOff checks that a failure after the archive has begun cuts the
// response off, so the browser fails the download instead of keeping a
// short archive, and that it is logged.
func TestZipCutOff(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*spy)
		names []string
	}{
		{"missing later file", nil, []string{"X.jpg", "gone.fit"}},
		{"read fault", func(s *spy) {
			n := 0
			s.readFault = func() error {
				if n++; n > 2 {
					return errors.New("synthetic read fault")
				}
				return nil
			}
		}, []string{"X.jpg", "X.fit", "X_thn.jpg"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, envOptions{setup: tt.setup})
			id := e.pick(t, "MyWorks/M 31", tt.names...)
			func() {
				defer func() {
					if r := recover(); r != http.ErrAbortHandler {
						t.Fatalf("recovered %v, want http.ErrAbortHandler", r)
					}
				}()
				e.serve("GET", "/zip?id="+id)
			}()
			if e.logs.count("request failed", "M 31") != 1 {
				t.Errorf("logs:\n%s", e.logs)
			}
		})
	}
}
