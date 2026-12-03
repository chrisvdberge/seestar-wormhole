package app

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// selectFiles posts a Browse selection of names in dir, as the page does,
// and returns the download's URL.
func (e *appEnv) selectFiles(dir string, names ...string) string {
	e.t.Helper()
	b, _ := json.Marshal(struct {
		Dir   string   `json:"dir"`
		Names []string `json:"names"`
	}{dir, names})
	w := e.serve("POST", "/browse/api/select", string(b), "Content-Type", "application/json", "Sec-Fetch-Site", "same-origin")
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil {
		e.t.Fatalf("select = %d %s", w.Code, w.Body)
	}
	return "/browse/zip?id=" + out.ID
}

// share is a telescope share of files a.txt to d.txt in MyWorks/M 31.
func share(t *testing.T) string {
	dir := t.TempDir()
	folder := filepath.Join(dir, "MyWorks", "M 31")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "c", "d"} {
		if err := os.WriteFile(filepath.Join(folder, n+".txt"), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Several files in a window go into the folder chosen, each under its own
// name; a file already there is skipped, not replaced, and one alert says
// how it went.
func TestSaveFiles(t *testing.T) {
	e, f := newNativeEnv(t)
	e.d.dir = share(t)
	f.answer = t.TempDir()
	if err := os.WriteFile(filepath.Join(f.answer, "b.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := e.serve("GET", e.selectFiles("MyWorks/M 31", "a.txt", "b.txt", "c.txt"), "")
	if w.Code != http.StatusNoContent || len(f.folders) != 1 || f.folders[0] != "" || len(f.saves) != 0 {
		t.Fatalf("save = %d, pickers %q, save dialogs %q", w.Code, f.folders, f.saves)
	}
	for n, want := range map[string]string{"a.txt": "a", "b.txt": "mine", "c.txt": "c"} {
		if b, _ := os.ReadFile(filepath.Join(f.answer, n)); string(b) != want {
			t.Errorf("%s = %q, want %q", n, b, want)
		}
	}
	if names, _ := os.ReadDir(f.answer); len(names) != 3 {
		t.Errorf("folder holds %v", names)
	}
	if want := "Saved 2 files. Skipped 1 file already in the folder. Folder: " + f.answer; len(f.alerts) != 1 || f.alerts[0] != want {
		t.Errorf("alerts %q, want %q", f.alerts, want)
	}
	// Cancel saves nothing and says nothing.
	f.alerts, f.answer = nil, ""
	if w := e.serve("GET", e.selectFiles("MyWorks/M 31", "d.txt"), ""); w.Code != http.StatusNoContent || len(f.alerts) != 0 {
		t.Errorf("Cancel = %d, alerts %q", w.Code, f.alerts)
	}
}

// The first failure stops the rest and says what was saved.
func TestSaveFilesFails(t *testing.T) {
	e, f := newNativeEnv(t)
	e.d.dir = share(t)
	f.answer = t.TempDir()
	e.serve("GET", e.selectFiles("MyWorks/M 31", "a.txt", "gone.txt", "c.txt"), "")
	if len(f.alerts) != 1 || !strings.HasPrefix(f.alerts[0], "Couldn't save gone.txt: ") ||
		!strings.HasSuffix(f.alerts[0], " Saved 1 file. Select the files again to save the rest.") {
		t.Errorf("alerts %q", f.alerts)
	}
	if names, _ := os.ReadDir(f.answer); len(names) != 1 || names[0].Name() != "a.txt" {
		t.Errorf("folder holds %v", names)
	}
}

// Without a window the browser gets one zip archive.
func TestSaveFilesBrowser(t *testing.T) {
	e := newAppEnv(t, savedAt(t.TempDir()))
	e.d.dir = share(t)
	w := e.serve("GET", e.selectFiles("MyWorks/M 31", "a.txt", "d.txt"), "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("download = %d %v", w.Code, w.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(zr.File) != 2 || zr.File[0].Name != "a.txt" || zr.File[1].Name != "d.txt" {
		t.Errorf("archive %v, %v", zr, err)
	}
}

// Before the telescope has a folder, a window says to choose one first.
func TestSaveFilesWaitsForFolder(t *testing.T) {
	e := newAppEnv(t, nil)
	f := &fakeNative{answer: t.TempDir()}
	e.s.native = f.native()
	e.d.dir = share(t)
	e.serve("GET", e.selectFiles("MyWorks/M 31", "a.txt"), "")
	if len(f.folders) != 0 || len(f.alerts) != 1 || f.alerts[0] != noFolderAlert {
		t.Errorf("pickers %q, alerts %q", f.folders, f.alerts)
	}
}
