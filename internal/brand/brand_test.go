package brand

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(b *Brand, path string) (*httptest.ResponseRecorder, bool) {
	w := httptest.NewRecorder()
	ok := b.ServePath(w, httptest.NewRequest("GET", path, nil), path)
	return w, ok
}

func TestNoBrand(t *testing.T) {
	if b, err := Load(filepath.Join(t.TempDir(), "missing")); b != nil || err != nil {
		t.Errorf("missing directory = %v, %v", b, err)
	}
	if b, err := Load(""); b != nil || err != nil {
		t.Errorf("no directory = %v, %v", b, err)
	}
	var b *Brand
	if info := b.Info(); info["custom"] != false || len(info["files"].([]string)) != 0 {
		t.Errorf("no brand = %v", info)
	}
	if _, ok := get(b, "/icon.svg"); ok || b.Has("/icon.svg") {
		t.Error("no brand served an icon")
	}
}

// A folder made for DevOpsObserve serves here as it is.
func TestObserveFolder(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "brand.json", `{"name": " Acme Watchtower "}`)
	write(t, dir, "logo-light.svg", `<svg id="light"/>`)
	write(t, dir, "logo-dark.svg", `<svg id="dark"/>`)
	write(t, dir, "icon.svg", `<svg id="icon"/>`)
	write(t, dir, "icon-192.png", "png192")
	write(t, dir, "secret.txt", "no")
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	info := b.Info()
	if info["name"] != "Acme Watchtower" || info["custom"] != true ||
		!slices.Equal(info["files"].([]string), []string{"/logo-light.svg", "/logo-dark.svg", "/icon.svg", "/icon-192.png"}) {
		t.Errorf("info = %v", info)
	}
	for path, body := range map[string]string{"/logo-light.svg": "light", "/logo-dark.svg": "dark", "/icon.svg": "icon", "/icon-192.png": "png192"} {
		w, ok := get(b, path)
		if !ok || w.Code != 200 || !strings.Contains(w.Body.String(), body) {
			t.Errorf("%s: %v %d %q", path, ok, w.Code, w.Body)
		}
		if w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s headers: %v", path, w.Header())
		}
	}
	if w, _ := get(b, "/icon.svg"); w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Errorf("icon type %q", w.Header().Get("Content-Type"))
	}
	// What the folder lacks is the built-in art's.
	if _, ok := get(b, "/icon-512.png"); ok {
		t.Error("served an icon-512 the folder lacks")
	}
}

// Folders made before v0.34.0 keep working: logo, mark and favicon.
func TestOlderNames(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "logo.png", "oldlogo")
	write(t, dir, "favicon.ico", "oldfav")
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The light logo stands in for the dark one; the favicon is the icon, typed by its own name.
	for path, body := range map[string]string{"/logo-light.svg": "oldlogo", "/logo-dark.svg": "oldlogo", "/icon.svg": "oldfav"} {
		if w, ok := get(b, path); !ok || w.Body.String() != body {
			t.Errorf("%s: %v %q", path, ok, w.Body)
		}
	}
	if w, _ := get(b, "/logo-light.svg"); w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("logo type %q", w.Header().Get("Content-Type"))
	}
	// mark comes before favicon; icon before both.
	write(t, dir, "mark.svg", "mark")
	if b, _ = Load(dir); !strings.Contains(func() string { w, _ := get(b, "/icon.svg"); return w.Body.String() }(), "mark") {
		t.Error("mark did not win over favicon")
	}
	write(t, dir, "icon.svg", "icon")
	if b, _ = Load(dir); !strings.Contains(func() string { w, _ := get(b, "/icon.svg"); return w.Body.String() }(), "icon") {
		t.Error("icon did not win over mark")
	}
	// The older address serves the brand's own files and nothing else in the folder.
	w := httptest.NewRecorder()
	b.Serve(w, httptest.NewRequest("GET", "/brand/logo.png", nil), "logo.png")
	if w.Code != 200 || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("/brand/logo.png: %d %v", w.Code, w.Header())
	}
	write(t, dir, "secret.txt", "no")
	for _, name := range []string{"secret.txt", "../brand.json", "brand.json", "favicon.ico"} {
		w = httptest.NewRecorder()
		b.Serve(w, httptest.NewRequest("GET", "/brand/x", nil), name)
		if w.Code != 404 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
}

func TestLimits(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "icon.svg", strings.Repeat("x", maxSize))
	os.Mkdir(filepath.Join(dir, "logo-light.svg"), 0o755)
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.Has("/icon.svg") || b.Has("/logo-light.svg") {
		t.Error("took a file over 2 MB or a directory")
	}
	write(t, dir, "brand.json", `{"name": 1}`)
	if _, err := Load(dir); err == nil {
		t.Error("a bad brand.json loaded")
	}
	write(t, dir, "brand.json", `{"name": "`+strings.Repeat("a", 81)+`"}`)
	if _, err := Load(dir); err == nil {
		t.Error("an 81-character name loaded")
	}
}
