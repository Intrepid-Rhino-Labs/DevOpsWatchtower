// Package api serves the collector's HTTP endpoints: ingest from agents and queries.
package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/brand"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/live"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/names"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
)

// MaxPoints is the default and the ceiling for points per series in a query response.
const MaxPoints = 1000

type Server struct {
	Store store.Tenant
	Auth  *auth.Service
	Live  *live.Hub
	// Events, when set, keeps chart annotations.
	Events *events.Store
	// Names, when set, adds the names servers report for themselves to the names API.
	Names *names.Reported
	// Alarms, when set, serves the alarms page and silences.
	Alarms *alarm.Engine
	// Retired, when set, records goodbyes and brings a source back on its next push.
	Retired *store.Retired
	// Deploys, when set, serves the deployments API.
	Deploys *deploy.Service
	// ECSTasks, when set, is the database the ECS import keeps standalone tasks in (ecs_tasks).
	ECSTasks *sql.DB
	// Minute and Hour are the rollup tiers the host page reads for ranges past 6 hours.
	Minute, Hour rollup.Reader
	// RawRetention is how long the store keeps raw samples; zero means DefaultRawRetention. The host page
	// reads a rollup for a window older than this.
	RawRetention time.Duration
	WebAuthn     *webauthn.WebAuthn
	// SSO, when set, offers sign-in through an OpenID Connect provider to people who linked their account
	// to it, and links accounts. Passkeys and email links work the same either way.
	SSO *sso.Client
	// Origin is the collector's public origin, such as https://watchtower.example.com. Browser requests
	// that change state must carry it, and session cookies are Secure when it is https.
	Origin string
	Logger *slog.Logger
	Now    func() time.Time
	// UI serves the dashboard for every path the API does not claim.
	UI http.Handler
	// Heartbeat overrides LiveHeartbeat, for tests.
	Heartbeat time.Duration
	// SignInLimit overrides SignInPerMinute; the browser tests, which all sign in from one address, raise it.
	SignInLimit int

	// Orgs, when set, lets people make, delete and switch organizations and edit an organization's rules;
	// without it the collector has only the home organization and those routes answer 404.
	Orgs OrgControl
	// SignUp lets anyone make an organization with a confirmed email address.
	SignUp bool
	// Limits, when set, caps what this organization may push and configure.
	Limits *Limits
	// Ingest, when set, caps agent pushes in progress at once; share one across organizations.
	Ingest *IngestGate
	// Status, when set, is the organization's public status page.
	Status *status.Service
	// Version is the collector's own version.
	Version string
	// Commit is the git commit it was built from, when known.
	Commit string
	// HostMode: each organization is at its own address (the home organization at the collector's own name,
	// every other at <handle>.<domain>, which is Origin), the address picks the organization, and a
	// session is the person's on every address of theirs (its cookie is for CookieDomain and below).
	HostMode     bool
	CookieDomain string
	// Brand, when set, is the collector's own name and art.
	Brand *brand.Brand
	// AgentReleases is the directory of agent tarballs (and their SHA256SUMS) the collector offers its
	// agents; empty or missing offers none.
	AgentReleases string

	seriesMu sync.Mutex
	seriesN  int
	seriesAt time.Time

	ceremonies ceremonies
	// kinds remembers each source's kind (host, app, task, ...) once worked out.
	kinds        sync.Map
	pushLimits   pushLimits
	limit        limiter
	machineLimit limiter
}

// SignInPerMinute is how many sign-in and link requests one address may make a minute, and
// EnrollPerMinute how many enrollment and mint requests.
const (
	SignInPerMinute = 20
	EnrollPerMinute = 600
)

func (s *Server) Handler() http.Handler {
	s.limit.perMin = SignInPerMinute
	s.machineLimit.perMin = EnrollPerMinute
	if s.SignInLimit > 0 {
		s.limit.perMin = s.SignInLimit
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+wire.IngestPath, s.ingest)
	mux.HandleFunc("GET /api/v1/query", s.readableAs(auth.ReadHistory, s.query))
	mux.HandleFunc("GET /api/v1/sources", s.readable(s.sources))
	mux.HandleFunc("GET /api/v1/fleet", s.readable(s.fleet))
	mux.HandleFunc("GET /api/v1/ecs/tasks", s.readable(s.ecsTasks))
	mux.HandleFunc("GET /api/v1/hosts/{source}", s.readableAs(auth.ReadHistory, s.ofSource(s.host)))
	mux.HandleFunc("GET /api/v1/hosts/{source}/containers", s.readableAs(auth.ReadHistory, s.ofSource(s.containers)))
	mux.HandleFunc("GET /api/v1/alarms", s.readableAs(auth.ReadAlarms, s.alarms))
	mux.HandleFunc("POST /api/v1/push", s.push)
	mux.HandleFunc("POST /api/v1/events", s.addEvent)
	mux.HandleFunc("GET /api/v1/events", s.signedIn(false, s.listEvents))
	mux.HandleFunc("GET /api/v1/hosts/{source}/metrics", s.readableAs(auth.ReadHistory, s.ofSource(s.metrics)))
	mux.HandleFunc("POST /api/v1/admin/app-tokens", s.signedIn(true, s.newAppToken))
	mux.HandleFunc("PUT /api/v1/admin/groups/{name}", s.signedIn(true, s.setGroup))
	mux.HandleFunc("PUT /api/v1/admin/sources/{source}", s.signedIn(true, s.setSource))
	mux.HandleFunc("POST /api/v1/admin/sources/{source}/remove", s.signedIn(true, s.removeSource))
	mux.HandleFunc("POST /api/v1/sources/{source}/retire", s.retireSource)
	mux.HandleFunc("POST /api/v1/admin/silences", s.signedIn(true, s.newSilence))
	mux.HandleFunc("POST /api/v1/admin/silences/{id}/end", s.signedIn(true, s.endSilence))
	mux.HandleFunc("GET /api/v1/live/{source}", s.signedIn(false, s.liveStream))
	if s.UI != nil {
		mux.Handle("GET /", s.silentSignIn(s.UI))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	s.authRoutes(mux)
	s.ssoRoutes(mux)
	s.deploymentRoutes(mux)
	s.orgRoutes(mux)
	s.statusRoutes(mux)
	s.agentRoutes(mux)
	mux.HandleFunc("GET /api/v1/brand", func(w http.ResponseWriter, r *http.Request) {
		info := s.Brand.Info()
		info["version"] = s.Version
		info["commit"] = s.Commit
		writeJSON(w, info)
	})
	mux.HandleFunc("GET /brand/{file}", func(w http.ResponseWriter, r *http.Request) { s.Brand.Serve(w, r, r.PathValue("file")) })
	// The page's icons and logos: the brand directory's, where it has them, else the dashboard's own.
	for _, f := range brand.Files {
		mux.HandleFunc("GET "+f.Path, func(w http.ResponseWriter, r *http.Request) {
			if !s.Brand.ServePath(w, r, f.Path) {
				s.builtIn(w, r)
			}
		})
	}
	// The tab icon's address before v0.34.0.
	mux.HandleFunc("GET /favicon.png", func(w http.ResponseWriter, r *http.Request) {
		if !s.Brand.ServePath(w, r, "/icon.svg") {
			http.Redirect(w, r, "/icon.svg", http.StatusMovedPermanently)
		}
	})
	mux.HandleFunc("GET /manifest.webmanifest", s.manifest)
	return mux
}

// builtIn answers with the dashboard's own copy of a file, or nothing when the collector has no dashboard.
func (s *Server) builtIn(w http.ResponseWriter, r *http.Request) {
	if s.UI == nil {
		http.NotFound(w, r)
		return
	}
	s.UI.ServeHTTP(w, r)
}

// manifest describes the dashboard as an installable app, under the brand's name.
func (s *Server) manifest(w http.ResponseWriter, r *http.Request) {
	name, short := "DevOpsWatchtower", "Watchtower"
	if s.Brand != nil && s.Brand.Name != "" {
		name, short = s.Brand.Name, s.Brand.Name
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-cache")
	json.NewEncoder(w).Encode(map[string]any{
		"name": name, "short_name": short, "start_url": "/", "scope": "/", "display": "standalone",
		"background_color": "#0d0d0d", "theme_color": "#0d0d0d",
		"icons": []map[string]string{
			{"src": "/icon-192.png", "sizes": "192x192", "type": "image/png"},
			{"src": "/icon-512.png", "sizes": "512x512", "type": "image/png"},
			{"src": "/icon-maskable-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable"},
		},
	})
}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	tok, err := s.Auth.PushToken(token)
	if err != nil {
		http.Error(w, "push token unknown, revoked or not a source token", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Content-Encoding") != wire.ContentEncoding || r.Header.Get("Content-Type") != wire.ContentType {
		http.Error(w, "want Content-Type "+wire.ContentType+" and Content-Encoding "+wire.ContentEncoding, http.StatusUnsupportedMediaType)
		return
	}
	// Before the body is read: a push turned away costs the collector nothing, and its agent keeps the
	// batches and tries again after its backoff.
	if s.Ingest != nil {
		if !s.Ingest.enter(r.Context()) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "collector busy; try again", http.StatusServiceUnavailable)
			return
		}
		defer s.Ingest.leave()
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, wire.MaxCompressed))
	if err != nil {
		http.Error(w, "body: "+err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	req, err := wire.DecodePush(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Source != tok.Source {
		http.Error(w, "this token pushes for "+tok.Source+" only", http.StatusForbidden)
		return
	}
	if why := s.overLimit(req.Source); why != "" {
		w.Header().Set("Retry-After", "60")
		http.Error(w, why, http.StatusTooManyRequests)
		return
	}
	resp, err := s.Store.Ingest(r.Context(), req)
	if err != nil {
		s.logger().Error("ingest", "source", req.Source, "err", err)
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := s.retire(req.Source, req.GoodbyeReason); err != nil {
		s.logger().Error("goodbye", "source", req.Source, "err", err)
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	out, err := wire.EncodeResponse(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", wire.ContentType)
	w.Write(out)
}

type querySeries struct {
	Metric string            `json:"metric"`
	Labels map[string]string `json:"labels"`
	// Points are [unix milliseconds, value] pairs.
	Points [][2]float64 `json:"points"`
	// Thinned is true when the series had more points than max_points and every nth was kept.
	Thinned bool `json:"thinned,omitempty"`
}

// query takes metric (required), source, start and end (unix seconds, RFC 3339, or a duration before
// now such as 15m), max_points, and label.<name>=<value> filters.
//
// tier picks what it reads: raw samples, or the minute or hour rollups, whose series each carry an agg
// label (min, max, sum, count, last, and increase for counters; agg= keeps one). Left out, it is raw while
// start is inside the raw retention (unless agg is given), minute while inside the minute tier's, and hour
// beyond.
func (s *Server) query(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	metric := q.Get("metric")
	if metric == "" {
		http.Error(w, "metric is required", http.StatusBadRequest)
		return
	}
	end, err := parseTime(q.Get("end"), now(), now())
	if err != nil {
		http.Error(w, "end: "+err.Error(), http.StatusBadRequest)
		return
	}
	start, err := parseTime(q.Get("start"), end.Add(-15*time.Minute), now())
	if err != nil {
		http.Error(w, "start: "+err.Error(), http.StatusBadRequest)
		return
	}
	maxPoints := MaxPoints
	if v := q.Get("max_points"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			http.Error(w, "max_points must be a positive integer", http.StatusBadRequest)
			return
		}
		maxPoints = min(n, MaxPoints)
	}
	// A read token kept to groups names one source of its groups: with none, the query would read every
	// source's series.
	if groupLimited(r) != nil {
		if q.Get("source") == "" {
			http.Error(w, "this read token is kept to some groups: give a source", http.StatusBadRequest)
			return
		}
		if !s.maySource(r, q.Get("source")) {
			http.Error(w, "no such source", http.StatusNotFound)
			return
		}
	}
	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric)}
	if src := q.Get("source"); src != "" {
		matchers = append(matchers, labels.MustNewMatcher(labels.MatchEqual, "source", src))
	}
	for k, vs := range q {
		if name, ok := strings.CutPrefix(k, "label."); ok && len(vs) > 0 {
			matchers = append(matchers, labels.MustNewMatcher(labels.MatchEqual, name, vs[0]))
		}
	}

	tierName := q.Get("tier")
	if tierName == "" {
		switch {
		// Asking for an aggregate asks for a rollup: raw samples have none.
		case now().Sub(start) <= s.rawRetention() && q.Get("agg") == "":
			tierName = "raw"
		case now().Sub(start) <= rollup.MinuteRetention:
			tierName = "minute"
		default:
			tierName = "hour"
		}
	}
	var tier rollup.Reader
	switch tierName {
	case "raw":
		if q.Get("agg") != "" {
			http.Error(w, "agg is for the minute and hour tiers; raw samples have none", http.StatusBadRequest)
			return
		}
	case "minute":
		tier = s.Minute
	case "hour":
		tier = s.Hour
	default:
		http.Error(w, "tier must be raw, minute or hour", http.StatusBadRequest)
		return
	}
	if tierName != "raw" {
		if tier == nil {
			http.Error(w, "no "+tierName+" rollup tier on this collector", http.StatusNotFound)
			return
		}
		if a := q.Get("agg"); a != "" {
			matchers = append(matchers, labels.MustNewMatcher(labels.MatchEqual, rollup.AggLabel, a))
		}
	}
	var series []store.Series
	if tier != nil {
		series, err = tier.Query(r.Context(), start.UnixMilli(), end.UnixMilli(), matchers...)
	} else {
		series, err = s.Store.Query(r.Context(), start.UnixMilli(), end.UnixMilli(), matchers...)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]querySeries, 0, len(series))
	for _, sr := range series {
		qs := querySeries{Metric: sr.Labels.Get(store.NameLabel), Labels: map[string]string{}}
		sr.Labels.Range(func(l labels.Label) {
			if !strings.HasPrefix(l.Name, "__") {
				qs.Labels[l.Name] = l.Value
			}
		})
		stride := 1
		if len(sr.Points) > maxPoints {
			stride = (len(sr.Points) + maxPoints - 1) / maxPoints
			qs.Thinned = true
		}
		for i := 0; i < len(sr.Points); i += stride {
			p := sr.Points[i]
			qs.Points = append(qs.Points, [2]float64{float64(p.T), p.V})
		}
		out = append(out, qs)
	}
	resp := map[string]any{"series": out, "tier": tierName}
	if tier != nil {
		resp["step_ms"] = tier.Interval().Milliseconds()
	}
	writeJSON(w, resp)
}

func (s *Server) sources(w http.ResponseWriter, r *http.Request) {
	srcs := s.Store.Sources()
	if t := groupLimited(r); t != nil {
		// Kept to its groups' sources, and so never an ECS task or service: the imported ones belong to no
		// group, and the token may not name the computers group that task agents enroll in.
		groups, err := s.Auth.SourceGroups()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		srcs = slices.DeleteFunc(srcs, func(src store.Source) bool { return !t.MayGroup(groups[src.Name]) })
	}
	slices.SortFunc(srcs, func(a, b store.Source) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, map[string]any{"sources": srcs})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Default().Error("write json", "err", err)
	}
}

var errTime = errors.New("want unix seconds, RFC 3339, or a duration such as 15m")

func parseTime(v string, def, now time.Time) (time.Time, error) {
	if v == "" {
		return def, nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		sec := int64(f)
		return time.Unix(sec, int64((f-float64(sec))*1e9)), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t, nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("%q: %w", v, errTime)
}

// retire records a goodbye for reason, or, for a push without one (reason empty), brings the source back.
func (s *Server) retire(source, reason string) error {
	if s.Retired == nil {
		return nil
	}
	if reason != "" {
		return s.Retired.Retire(source, reason, s.now())
	}
	return s.Retired.Return(source)
}
