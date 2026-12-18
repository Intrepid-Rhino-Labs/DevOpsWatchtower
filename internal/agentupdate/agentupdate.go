// Package agentupdate moves agents to the release their collector runs. The collector serves the agent
// tarballs it was installed with (and their SHA-256s); an agent, asked from the dashboard, writes a
// request file, and a root-owned updater (watchtower-agent update) fetches the tarball for its
// architecture from the collector over TLS, checks its SHA-256 and the new binary's version, and puts it in
// place of the old one.
package agentupdate

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// File is one agent tarball the collector offers.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// Release is the agent release a collector offers: its version and a tarball per platform
// ("linux_arm64", "darwin_arm64"), and whether this agent has been asked to move to it.
type Release struct {
	Version string          `json:"version"`
	Files   map[string]File `json:"files"`
	Update  bool            `json:"update,omitempty"`
}

var tarballRE = regexp.MustCompile(`^watchtower-agent_(v\d+\.\d+\.\d+)_((?:linux|darwin)_(?:arm64|amd64))\.tar\.gz$`)

// Load reads the agent tarballs in dir from its SHA256SUMS. A collector installed without them offers none.
func Load(dir string) (Release, error) {
	f, err := os.Open(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return Release{}, err
	}
	defer f.Close()
	rel := Release{Files: map[string]File{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		sum, name, ok := strings.Cut(strings.TrimSpace(sc.Text()), "  ")
		if !ok {
			continue
		}
		m := tarballRE.FindStringSubmatch(name)
		if m == nil || len(sum) != 64 {
			continue
		}
		if rel.Version != "" && rel.Version != m[1] {
			return Release{}, fmt.Errorf("%s: more than one version", dir)
		}
		rel.Version = m[1]
		rel.Files[m[2]] = File{Name: name, SHA256: sum}
	}
	if err := sc.Err(); err != nil {
		return Release{}, err
	}
	if rel.Version == "" {
		return Release{}, fmt.Errorf("%s: no agent tarballs in SHA256SUMS", dir)
	}
	return rel, nil
}

// Newer says whether version a is after b. A version that is not vX.Y.Z, such as "dev", is before any.
func Newer(a, b string) bool {
	pa, oka := parse(a)
	pb, okb := parse(b)
	switch {
	case !oka:
		return false
	case !okb:
		return true
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parse(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if !strings.HasPrefix(v, "v") || len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Fetch asks a collector for its agent release. With a token, the collector also says whether this agent
// has been asked to update; own is this agent's version, which tells the collector when it has.
func Fetch(ctx context.Context, client *http.Client, collector, token, own string) (Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(collector, "/")+"/api/v1/agent/release?version="+url.QueryEscape(own), nil)
	if err != nil {
		return Release{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return Release{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("agent release: %s", res.Status)
	}
	var rel Release
	return rel, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&rel)
}

// ErrChecksum refuses a download whose SHA-256 is not the one the collector gave.
var ErrChecksum = errors.New("the download's SHA-256 does not match")

// Install fetches rel's tarball for platform from the collector, checks its SHA-256, takes the agent binary
// out of it, checks the binary reports rel's version (version runs it with --version), and renames it over
// target. Nothing replaces target unless every check passes.
func Install(ctx context.Context, client *http.Client, collector string, rel Release, platform, target string, version func(path string) (string, error)) error {
	f, ok := rel.Files[platform]
	if !ok {
		return fmt.Errorf("the collector offers no agent for %s", platform)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(collector, "/")+"/api/v1/agent/release/"+url.PathEscape(f.Name), nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", f.Name, res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 256<<20))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != f.SHA256 {
		return ErrChecksum
	}
	want := strings.TrimSuffix(f.Name, ".tar.gz") + "/watchtower-agent"
	gz, err := gzip.NewReader(strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	tmp := filepath.Join(filepath.Dir(target), ".watchtower-agent.new")
	found := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if h.Name != want || h.Typeflag != tar.TypeReg {
			continue
		}
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, 128<<20))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(tmp)
			return err
		}
		found = true
		break
	}
	if !found {
		return fmt.Errorf("%s has no %s", f.Name, want)
	}
	if got, err := version(tmp); err != nil || strings.TrimSpace(got) != rel.Version {
		os.Remove(tmp)
		return fmt.Errorf("the new binary says it is %q, not %s (%v)", strings.TrimSpace(got), rel.Version, err)
	}
	return os.Rename(tmp, target)
}

// Poll asks the collector every interval whether this agent should update, and when it should, writes
// the request file the root-owned updater watches. It returns when ctx ends.
func Poll(ctx context.Context, client *http.Client, collector, token, own, requestFile string, interval time.Duration, logf func(string, ...any)) {
	wait := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = interval
		rel, err := Fetch(ctx, client, collector, token, own)
		if err != nil {
			if ctx.Err() == nil {
				logf("agent release", "err", err)
			}
			continue
		}
		if rel.Update && Newer(rel.Version, own) {
			if err := os.WriteFile(requestFile, []byte(rel.Version+"\n"), 0o644); err != nil {
				logf("update request", "err", err)
				continue
			}
			logf("update requested", "to", rel.Version)
		}
	}
}
