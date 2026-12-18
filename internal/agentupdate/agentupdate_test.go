package agentupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v0.14.0", "v0.13.0", true}, {"v0.13.0", "v0.13.0", false}, {"v0.9.0", "v0.10.0", false}, {"v1.0.0", "v0.99.9", true},
		{"v0.1.0", "dev", true}, {"dev", "v0.1.0", false}, {"garbage", "dev", false}} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func tarball(t *testing.T, name string, binary []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	dir := name[:len(name)-len(".tar.gz")]
	tw.WriteHeader(&tar.Header{Name: dir + "/LICENSE", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	tw.Write([]byte("ok"))
	tw.WriteHeader(&tar.Header{Name: dir + "/watchtower-agent", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
	tw.Write(binary)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// The collector's directory is read from SHA256SUMS; the agent fetches, checks and installs from it.
func TestLoadFetchAndInstall(t *testing.T) {
	dir := t.TempDir()
	name := "watchtower-agent_v0.14.0_linux_arm64.tar.gz"
	data := tarball(t, name, []byte("new binary"))
	sum := sha256.Sum256(data)
	os.WriteFile(filepath.Join(dir, name), data, 0o644)
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"+"bad line\n"), 0o644)
	rel, err := Load(dir)
	if err != nil || rel.Version != "v0.14.0" || rel.Files["linux_arm64"].Name != name {
		t.Fatalf("load = %+v, %v", rel, err)
	}
	if _, err := Load(t.TempDir()); err == nil {
		t.Error("a directory without SHA256SUMS loaded")
	}
	served := data
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/release":
			rel := rel
			rel.Update = r.Header.Get("Authorization") == "Bearer tok" && r.URL.Query().Get("version") == "v0.13.0"
			jsonOut(w, rel)
		case "/api/v1/agent/release/" + name:
			w.Write(served)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	got, err := Fetch(context.Background(), srv.Client(), srv.URL, "tok", "v0.13.0")
	if err != nil || !got.Update || got.Version != "v0.14.0" {
		t.Fatalf("fetch = %+v, %v", got, err)
	}
	target := filepath.Join(t.TempDir(), "watchtower-agent")
	os.WriteFile(target, []byte("old binary"), 0o755)
	says := func(v string) func(string) (string, error) {
		return func(string) (string, error) { return v + "\n", nil }
	}
	// A binary that reports another version is not put in place.
	if err := Install(context.Background(), srv.Client(), srv.URL, got, "linux_arm64", target, says("v0.13.9")); err == nil {
		t.Error("installed a binary that reports the wrong version")
	}
	if b, _ := os.ReadFile(target); string(b) != "old binary" {
		t.Errorf("target after a refused install = %q", b)
	}
	// A download that is not the one the collector named is refused.
	served = tarball(t, name, []byte("tampered"))
	if err := Install(context.Background(), srv.Client(), srv.URL, got, "linux_arm64", target, says("v0.14.0")); !errors.Is(err, ErrChecksum) {
		t.Errorf("tampered download: %v", err)
	}
	served = data
	if err := Install(context.Background(), srv.Client(), srv.URL, got, "linux_amd64", target, says("v0.14.0")); err == nil {
		t.Error("installed for a platform the collector does not offer")
	}
	if err := Install(context.Background(), srv.Client(), srv.URL, got, "linux_arm64", target, says("v0.14.0")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "new binary" {
		t.Errorf("target = %q", b)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", fi.Mode())
	}
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func TestLoadOffersMacAgents(t *testing.T) {
	dir := t.TempDir()
	sums := ""
	for _, p := range []string{"linux_arm64", "linux_amd64", "darwin_arm64", "darwin_amd64"} {
		sums += "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  watchtower-agent_v0.25.0_" + p + ".tar.gz\n"
	}
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o644)
	rel, err := Load(dir)
	if err != nil || len(rel.Files) != 4 || rel.Files["darwin_arm64"].Name != "watchtower-agent_v0.25.0_darwin_arm64.tar.gz" {
		t.Fatalf("load = %+v, %v", rel, err)
	}
}
