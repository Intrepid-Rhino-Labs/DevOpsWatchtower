// Package brand lets a self-hosted collector carry its own name and art, without a rebuild. A brand
// directory holds any of:
//
//	brand.json              {"name": "Acme Monitoring"}
//	logo-light.svg          the logo for light surfaces (sign-in pages, the sidebar)
//	logo-dark.svg           the same for dark surfaces (default: logo-light)
//	icon.svg                the square icon: the browser tab, the collapsed sidebar and the phone header
//	apple-touch-icon.png    180 px, for a home screen on iOS
//	icon-192.png            192 px, for an installed app
//	icon-512.png            512 px, the same
//	icon-maskable-512.png   512 px, with the artwork inside the central 80% circle
//
// These are the files DevOpsObserve's brand folder takes, so one folder can serve both. Each may be any of svg,
// png, webp, jpg or ico, whatever its name says. Older names still work: logo for logo-light, and mark or
// favicon for icon. Anything missing keeps the built-in art.
package brand

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// A File is one piece of art a brand may replace: the path the page asks for, and the names a brand directory
// may give it, the first found winning.
type File struct {
	Path  string
	Names []string
}

// Files are the art a brand may replace.
var Files = []File{
	{"/logo-light.svg", []string{"logo-light", "logo"}},
	{"/logo-dark.svg", []string{"logo-dark"}},
	{"/icon.svg", []string{"icon", "mark", "favicon"}},
	{"/apple-touch-icon.png", []string{"apple-touch-icon"}},
	{"/icon-192.png", []string{"icon-192"}},
	{"/icon-512.png", []string{"icon-512"}},
	{"/icon-maskable-512.png", []string{"icon-maskable-512"}},
}

var exts = []string{".svg", ".png", ".webp", ".jpg", ".ico"}

// maxSize is the largest art file a brand may carry.
const maxSize = 2 << 20

// Brand is a loaded brand directory.
type Brand struct {
	Name  string
	dir   string
	files map[string]string // page path -> file name in dir
}

// Load reads a brand directory; a missing directory is no brand (nil, nil).
func Load(dir string) (*Brand, error) {
	if dir == "" {
		return nil, nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	b := &Brand{dir: dir, files: map[string]string{}}
	if data, err := os.ReadFile(filepath.Join(dir, "brand.json")); err == nil {
		var v struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, errors.New("brand.json: " + err.Error())
		}
		b.Name = strings.TrimSpace(v.Name)
		if len(b.Name) > 80 {
			return nil, errors.New("brand.json: the name is at most 80 characters")
		}
	}
	for _, f := range Files {
	names:
		for _, name := range f.Names {
			for _, ext := range exts {
				if fi, err := os.Stat(filepath.Join(dir, name+ext)); err == nil && fi.Mode().IsRegular() && fi.Size() < maxSize {
					b.files[f.Path] = name + ext
					break names
				}
			}
		}
	}
	// A brand's own light logo stands in for its dark one, rather than the built-in art beside it.
	if b.files["/logo-dark.svg"] == "" && b.files["/logo-light.svg"] != "" {
		b.files["/logo-dark.svg"] = b.files["/logo-light.svg"]
	}
	return b, nil
}

// Info is what the dashboard needs: the name, whether the collector has a brand at all, and the art it replaces.
func (b *Brand) Info() map[string]any {
	out := map[string]any{"name": "", "custom": false, "files": []string{}}
	if b == nil {
		return out
	}
	files := []string{}
	for _, f := range Files {
		if b.files[f.Path] != "" {
			files = append(files, f.Path)
		}
	}
	out["name"] = b.Name
	out["custom"] = b.Name != "" || len(files) > 0
	out["files"] = files
	return out
}

// Has says whether the brand replaces the art at a page path (one of Files).
func (b *Brand) Has(path string) bool {
	return b != nil && b.files[path] != ""
}

// ServePath answers a page path (one of Files) with the brand's file, if it has one, and says whether it did.
func (b *Brand) ServePath(w http.ResponseWriter, r *http.Request, path string) bool {
	if !b.Has(path) {
		return false
	}
	serve(w, r, filepath.Join(b.dir, b.files[path]))
	return true
}

// Serve answers /brand/<file>, the older address of a brand's files, for the brand's own files only.
func (b *Brand) Serve(w http.ResponseWriter, r *http.Request, name string) {
	if b != nil {
		for _, f := range b.files {
			if f == name {
				serve(w, r, filepath.Join(b.dir, f))
				return
			}
		}
	}
	http.NotFound(w, r)
}

// serve sends one art file. Its type comes from its own name, so the icon.svg path may carry a PNG. An SVG is an
// image, never a page: the response's policy lets nothing in it run.
func serve(w http.ResponseWriter, r *http.Request, file string) {
	f, err := os.Open(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filepath.Base(file), fi.ModTime(), f)
}
