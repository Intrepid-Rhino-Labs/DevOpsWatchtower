package api

import (
	"bytes"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/agentupdate"
)

func (s *Server) agentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/agent/release", s.machineLimited(s.agentReleaseInfo))
	mux.HandleFunc("GET /api/v1/agent/release/{file}", s.machineLimited(s.agentTarball))
	mux.HandleFunc("GET /api/v1/agent/install-macos.sh", s.machineLimited(s.macInstaller))
	mux.HandleFunc("POST /api/v1/admin/agents/update", s.signedIn(true, s.requestAgentUpdates))
}

func (s *Server) agentRelease() (agentupdate.Release, error) {
	if s.AgentReleases == "" {
		return agentupdate.Release{}, errNoReleases
	}
	return agentupdate.Load(s.AgentReleases)
}

type apiError string

func (e apiError) Error() string { return string(e) }

const errNoReleases = apiError("this collector offers no agent releases")

// agentReleaseInfo is the agent release this collector offers. An agent asking with its push token also
// learns whether it has been asked to update; asking with the release's own version clears the request.
func (s *Server) agentReleaseInfo(w http.ResponseWriter, r *http.Request) {
	rel, err := s.agentRelease()
	if err != nil {
		http.Error(w, errNoReleases.Error(), http.StatusNotFound)
		return
	}
	if b := bearer(r); b != "" {
		tok, err := s.Auth.PushToken(b)
		if err != nil {
			http.Error(w, "token unknown or revoked", http.StatusUnauthorized)
			return
		}
		if own := r.URL.Query().Get("version"); own == rel.Version {
			s.Auth.DB.Exec(`DELETE FROM agent_updates WHERE source = ?`, tok.Source)
		} else {
			var n int
			s.Auth.DB.QueryRow(`SELECT count(*) FROM agent_updates WHERE source = ?`, tok.Source).Scan(&n)
			rel.Update = n > 0
		}
	}
	writeJSON(w, rel)
}

// agentTarball serves one of the offered tarballs, by the name in SHA256SUMS only.
func (s *Server) agentTarball(w http.ResponseWriter, r *http.Request) {
	rel, err := s.agentRelease()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("file")
	for _, f := range rel.Files {
		if f.Name == name && !strings.ContainsAny(name, "/\\") {
			w.Header().Set("Content-Type", "application/gzip")
			http.ServeFile(w, r, filepath.Join(s.AgentReleases, name))
			return
		}
	}
	http.NotFound(w, r)
}

// requestAgentUpdates asks the named sources' agents to move to the offered release. Each agent asks the
// collector every 10 minutes, so the update starts within that.
func (s *Server) requestAgentUpdates(w http.ResponseWriter, r *http.Request) {
	rel, err := s.agentRelease()
	if err != nil {
		http.Error(w, errNoReleases.Error(), http.StatusNotFound)
		return
	}
	var body struct {
		Sources []string `json:"sources"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Sources) == 0 || len(body.Sources) > 1000 {
		http.Error(w, `want {"sources": [...]}`, http.StatusBadRequest)
		return
	}
	p := person(r)
	for _, src := range body.Sources {
		if _, err := s.Auth.DB.Exec(`INSERT INTO agent_updates (source, requested, requested_by) VALUES (?, ?, ?)
			ON CONFLICT(source) DO UPDATE SET requested = excluded.requested, requested_by = excluded.requested_by`, src, s.now().Unix(), p.Email); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.Auth.Audit(p.Email, "agent update", strings.Join(body.Sources, ", ")+" to "+rel.Version)
	writeJSON(w, map[string]any{"requested": len(body.Sources), "version": rel.Version})
}

// updatesRequested lists the sources asked to update and not yet there.
func (s *Server) updatesRequested() []string {
	rows, err := s.Auth.DB.Query(`SELECT source FROM agent_updates ORDER BY source`)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var src string
		rows.Scan(&src)
		out = append(out, src)
	}
	return out
}

// macInstallerScript fetches this collector's Mac agent for the Mac's chip, checks it against the
// SHA-256 the collector holds, and runs the install-macos.sh inside it with this collector filled in.
// Enroll my Mac on the dashboard shows the one line that runs it with a fresh enrollment code.
var macInstallerScript = template.Must(template.New("").Parse(`#!/bin/sh
# Installs the DevOpsWatchtower agent {{.Version}} on this Mac from {{.Collector}}, and enrolls it with
# WATCHTOWER_CODE. Run it as root (sudo). WATCHTOWER_SOURCE names the Mac (default: its local host name).
set -eu
collector='{{.Collector}}'
case "$(uname -s) $(uname -m)" in
{{- range .Files}}
  '{{.Uname}}') name='{{.Name}}'; sum='{{.SHA256}}' ;;
{{- end}}
  Darwin*) echo "this collector offers no DevOpsWatchtower agent for a $(uname -m) Mac" >&2; exit 2 ;;
  *) echo "this installs the DevOpsWatchtower agent on a Mac; on Linux use the agent tarball's install.sh" >&2; exit 2 ;;
esac
[ "$(id -u)" = 0 ] || { echo "run it with sudo" >&2; exit 2; }
[ -n "${WATCHTOWER_CODE:-}" ] || [ -n "${WATCHTOWER_GROUP_KEY:-}" ] || { echo "WATCHTOWER_CODE is not set: make a code with Enroll my Mac on the dashboard" >&2; exit 2; }
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL "$collector/api/v1/agent/release/$name" -o "$work/agent.tar.gz"
echo "$sum  $work/agent.tar.gz" | shasum -a 256 -c - >/dev/null || { echo "the download does not match its SHA-256" >&2; exit 1; }
tar -xzf "$work/agent.tar.gz" -C "$work"
WATCHTOWER_COLLECTOR="$collector" "$work/${name%.tar.gz}/install-macos.sh"
`))

// safeOrigin is what a collector origin may hold to be put in the script between single quotes.
var safeOrigin = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+$`)

// macInstaller serves macInstallerScript, or 404 when the collector offers no Mac agent.
func (s *Server) macInstaller(w http.ResponseWriter, r *http.Request) {
	rel, err := s.agentRelease()
	if err != nil {
		http.Error(w, errNoReleases.Error(), http.StatusNotFound)
		return
	}
	type file struct{ Uname, Name, SHA256 string }
	var files []file
	for platform, uname := range map[string]string{"darwin_arm64": "Darwin arm64", "darwin_amd64": "Darwin x86_64"} {
		if f, ok := rel.Files[platform]; ok {
			files = append(files, file{uname, f.Name, f.SHA256})
		}
	}
	if len(files) == 0 {
		http.Error(w, "this collector offers no Mac agent; it needs a release with darwin agents (v0.26.0 or later)", http.StatusNotFound)
		return
	}
	if files[0].Uname > files[len(files)-1].Uname { // the same script every time
		files[0], files[len(files)-1] = files[len(files)-1], files[0]
	}
	collector := strings.TrimRight(s.Origin, "/")
	if !safeOrigin.MatchString(collector) {
		http.Error(w, "the collector's --origin is not a plain URL", http.StatusInternalServerError)
		return
	}
	var out bytes.Buffer
	if err := macInstallerScript.Execute(&out, map[string]any{"Collector": collector, "Version": rel.Version, "Files": files}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Write(out.Bytes())
}
