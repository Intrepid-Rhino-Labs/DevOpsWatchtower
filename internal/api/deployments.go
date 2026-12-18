package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
)

// The deployments API answers in JSON throughout, errors as {"error": ...}, since deploy tools read it.

func jsonError(w http.ResponseWriter, code int, msg string, extra ...string) {
	body := map[string]string{"error": msg}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i]] = extra[i+1]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	writeJSON(w, body)
}

func (s *Server) deploymentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/deployments", s.startDeployment)
	mux.HandleFunc("GET /api/v1/deployments", s.listDeployments)
	mux.HandleFunc("GET /api/v1/deployments/{id}", s.getDeployment)
	mux.HandleFunc("GET /api/v1/deployments/{id}/wait", s.waitDeployment)
	mux.HandleFunc("POST /api/v1/deployments/{id}/extend", s.extendDeployment)
	mux.HandleFunc("GET /api/v1/deployments/{id}/settled", s.deploymentSettled)
	mux.HandleFunc("POST /api/v1/deployments/{id}/live", s.liveDeployment)
	mux.HandleFunc("POST /api/v1/deployments/{id}/done", s.finishDeployment)
	mux.HandleFunc("GET /api/v1/hosts/{source}/deployments", s.signedIn(false, s.hostDeployments))
	mux.HandleFunc("GET /api/v1/admin/deploy-hooks", s.signedIn(true, s.listHooks))
	mux.HandleFunc("POST /api/v1/admin/deploy-hooks", s.signedIn(true, s.addHook))
	mux.HandleFunc("POST /api/v1/admin/deploy-hooks/{id}/test", s.signedIn(true, s.testHook))
	mux.HandleFunc("DELETE /api/v1/admin/deploy-hooks/{id}", s.signedIn(true, s.deleteHook))
}

func (s *Server) hooksEnabled(w http.ResponseWriter) bool {
	if s.Deploys == nil {
		jsonError(w, http.StatusNotFound, "deployments are not enabled on this collector")
		return false
	}
	return true
}

func (s *Server) listHooks(w http.ResponseWriter, r *http.Request) {
	if !s.hooksEnabled(w) {
		return
	}
	hooks, err := s.Deploys.Hooks(r.URL.Query().Get("target"))
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	writeJSON(w, map[string]any{"hooks": hooks, "private": s.Deploys.HooksPrivate})
}

// addHook registers a deploy hook and answers its secret, which is not shown again.
func (s *Server) addHook(w http.ResponseWriter, r *http.Request) {
	if !s.hooksEnabled(w) {
		return
	}
	var req deploy.HookRequest
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, `want {"target": ..., "url": "https://...", "timeout_seconds": 30, "on_timeout": "proceed" or "hold"}`)
		return
	}
	actor := person(r).Email
	h, secret, err := s.Deploys.AddHook(actor, req)
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	s.Auth.Audit(actor, "deploy hook added", fmt.Sprintf("%s for %s: %s", h.ID, h.Target, h.URL))
	writeJSON(w, map[string]any{"hook": h, "secret": secret})
}

func (s *Server) deleteHook(w http.ResponseWriter, r *http.Request) {
	if !s.hooksEnabled(w) {
		return
	}
	h, err := s.Deploys.DeleteHook(r.PathValue("id"))
	if errors.Is(err, deploy.ErrNotFound) {
		jsonError(w, http.StatusNotFound, "no such hook")
		return
	}
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	s.Auth.Audit(person(r).Email, "deploy hook deleted", fmt.Sprintf("%s for %s: %s", h.ID, h.Target, h.URL))
	writeJSON(w, map[string]any{"deleted": h.ID})
}

// testHook sends a hook deployment.test and answers how it answered.
func (s *Server) testHook(w http.ResponseWriter, r *http.Request) {
	if !s.hooksEnabled(w) {
		return
	}
	c, err := s.Deploys.TestHook(r.Context(), r.PathValue("id"))
	if errors.Is(err, deploy.ErrNotFound) {
		jsonError(w, http.StatusNotFound, "no such hook")
		return
	}
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	writeJSON(w, c)
}

// deployCall is who calls a deployments endpoint. reader is set for a read token, which sees a window only
// as a windowView, and only of the targets it may read.
type deployCall struct {
	actor  string
	reader *auth.ReadToken
}

// view is what c may see of d.
func (c deployCall) view(d deploy.Deployment) any {
	if c.reader == nil {
		return d
	}
	return windowOf(d)
}

// windowView is a deployment window as a read token sees it: when it started, how long it should take and
// when it closed, without its scope, notes or who opened it.
type windowView struct {
	ID              string  `json:"id"`
	Target          string  `json:"target"`
	State           string  `json:"state"`
	StartedMs       int64   `json:"started_ms"`
	EstimateSeconds int     `json:"estimate_seconds"`
	DeadlineMs      int64   `json:"deadline_ms"`
	LiveMs          *int64  `json:"live_ms"`
	EndedMs         *int64  `json:"ended_ms"`
	Outcome         *string `json:"outcome"`
	Version         string  `json:"version"`
	// ReadyMs is when the target's deploy hooks had answered: the services that registered them have told
	// their front ends.
	ReadyMs *int64 `json:"ready_ms"`
}

func windowOf(d deploy.Deployment) windowView {
	return windowView{ID: d.ID, Target: d.Target, State: d.State, StartedMs: d.StartedMs, EstimateSeconds: d.EstimateSeconds,
		DeadlineMs: d.DeadlineMs, LiveMs: d.LiveMs, EndedMs: d.EndedMs, Outcome: d.Outcome, Version: d.Version, ReadyMs: d.ReadyMs}
}

// deployCaller names who calls a deployments endpoint: a deploy token, a read token that may read
// deployments, or a person by session cookie. A write takes the deploy token, or an admin whose request
// carries the collector's Origin; a read also takes any signed-in person and the read token.
func (s *Server) deployCaller(w http.ResponseWriter, r *http.Request, write bool) (deployCall, bool) {
	if s.Deploys == nil {
		jsonError(w, http.StatusNotFound, "deployments are not enabled on this collector")
		return deployCall{}, false
	}
	if b := bearer(r); b != "" {
		t, err := s.Auth.CheckDeployToken(b)
		if err == nil {
			return deployCall{actor: "deploy token " + t.Name + " (" + t.ID + ")"}, true
		}
		rt, rerr := s.Auth.CheckReadToken(b)
		switch {
		case rerr != nil:
			jsonError(w, http.StatusUnauthorized, "deploy token unknown or revoked")
		case write:
			jsonError(w, http.StatusForbidden, "a read token cannot change deployments")
		case !rt.May(auth.ReadDeployments):
			jsonError(w, http.StatusForbidden, "this read token may not read deployments")
		default:
			return deployCall{actor: "read token " + rt.Name + " (" + rt.ID + ")", reader: &rt}, true
		}
		return deployCall{}, false
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		jsonError(w, http.StatusUnauthorized, "send a deploy token or sign in")
		return deployCall{}, false
	}
	if write && r.Header.Get("Origin") != s.Origin {
		jsonError(w, http.StatusForbidden, "cross-origin request refused")
		return deployCall{}, false
	}
	p, err := s.Auth.Session(c.Value)
	if err == nil && s.HostMode {
		// As in signedIn: the address picks the organization, and the person works here as its member or not at all.
		if m, merr := s.Auth.Member(p.ID); merr == nil {
			p.Org, p.Role = m.Org, m.Role
		}
	}
	if err != nil || p.Org != s.Auth.OrgID() || p.Role == "" {
		jsonError(w, http.StatusUnauthorized, "send a deploy token or sign in")
		return deployCall{}, false
	}
	if write && p.Role != auth.Admin {
		jsonError(w, http.StatusForbidden, "admins only")
		return deployCall{}, false
	}
	return deployCall{actor: p.Email}, true
}

// deployment reads the window the path names, as one c may see: a read token kept to other targets is
// told there is no such deployment.
func (s *Server) deployment(w http.ResponseWriter, r *http.Request, c deployCall) (deploy.Deployment, bool) {
	d, err := s.Deploys.Get(r.PathValue("id"))
	if err == nil && c.reader != nil && !c.reader.MayTarget(d.Target) {
		err = deploy.ErrNotFound
	}
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return d, false
	}
	return d, true
}

func deployError(w http.ResponseWriter, d deploy.Deployment, err error) {
	var invalid deploy.ErrInvalid
	var running deploy.ErrRunning
	switch {
	case errors.As(err, &invalid):
		jsonError(w, http.StatusBadRequest, invalid.Reason)
	case errors.As(err, &running):
		jsonError(w, http.StatusConflict, running.Error(), "running_id", running.ID)
	case errors.Is(err, deploy.ErrNotFound):
		jsonError(w, http.StatusNotFound, "no such deployment")
	case errors.Is(err, deploy.ErrState):
		jsonError(w, http.StatusConflict, "not allowed: the deployment is "+d.State+outcomeText(d))
	default:
		jsonError(w, http.StatusInternalServerError, err.Error())
	}
}

func outcomeText(d deploy.Deployment) string {
	if d.Outcome != nil {
		return ", with outcome " + *d.Outcome
	}
	return ""
}

func (s *Server) startDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, true)
	if !ok {
		return
	}
	actor := c.actor
	var req deploy.StartRequest
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, `want {"target": ..., "scope": {"sources": [...], "groups": [...], "probes": [...]}, "estimate_seconds": ..., "description": ..., "version": ..., "caller": ...}`)
		return
	}
	d, err := s.Deploys.Start(r.Context(), actor, req)
	if err != nil {
		deployError(w, d, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]any{"id": d.ID, "deadline_ms": d.DeadlineMs, "estimate_seconds": d.EstimateSeconds,
		"settle_window_seconds": d.SettleWindowSeconds, "ready_ms": d.ReadyMs, "hooks": len(d.Hooks)})
}

func (s *Server) extendDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, true)
	if !ok {
		return
	}
	actor := c.actor
	var body struct {
		Seconds *int   `json:"seconds"`
		Reason  string `json:"reason"`
	}
	if err := readJSON(r, &body); err != nil || body.Seconds == nil {
		jsonError(w, http.StatusBadRequest, `want {"seconds": 60 to 86400, "reason": ...}`)
		return
	}
	d, err := s.Deploys.Extend(actor, r.PathValue("id"), *body.Seconds, body.Reason)
	if err != nil {
		deployError(w, d, err)
		return
	}
	writeJSON(w, map[string]any{"deadline_ms": d.DeadlineMs})
}

func (s *Server) deploymentSettled(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, false)
	if !ok {
		return
	}
	if _, ok := s.deployment(w, r, c); !ok {
		return
	}
	a, err := s.Deploys.Settled(r.Context(), r.PathValue("id"))
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	writeJSON(w, a)
}

// liveDeployment is the deploy tool saying the new version is up and passed its checks: readers waiting
// until live carry on, and the window stays open until the tool says done.
func (s *Server) liveDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, true)
	if !ok {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		jsonError(w, http.StatusBadRequest, `want {"note": ...} or no body`)
		return
	}
	d, err := s.Deploys.Live(c.actor, r.PathValue("id"), body.Note)
	if err != nil {
		deployError(w, d, err)
		return
	}
	writeJSON(w, map[string]any{"state": d.State, "live_ms": d.LiveMs})
}

func (s *Server) finishDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, true)
	if !ok {
		return
	}
	actor := c.actor
	var body struct {
		Outcome string `json:"outcome"`
		Note    string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil {
		jsonError(w, http.StatusBadRequest, `want {"outcome": "succeeded", "failed" or "rolled-back", "note": ...}`)
		return
	}
	d, err := s.Deploys.Finish(actor, r.PathValue("id"), body.Outcome, body.Note)
	if err != nil {
		deployError(w, d, err)
		return
	}
	writeJSON(w, map[string]any{"state": d.State})
}

func (s *Server) getDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, false)
	if !ok {
		return
	}
	if d, ok := s.deployment(w, r, c); ok {
		writeJSON(w, c.view(d))
	}
}

// Bounds of a wait: a reader holding off its calls asks again when one times out.
const (
	DefaultWait = 60 * time.Second
	MaxWait     = 120 * time.Second
)

// waitDeployment answers as soon as the window is no longer running, or at the timeout with it still
// running, so a reader that holds off while a deploy runs wakes when it closes instead of polling. With
// until=live it also answers as soon as the deploy tool says the new version is live, before it settles.
func (s *Server) waitDeployment(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, false)
	if !ok {
		return
	}
	timeout := DefaultWait
	if v := r.URL.Query().Get("timeout"); v != "" {
		d, err := time.ParseDuration(v)
		if n, nerr := strconv.Atoi(v); nerr == nil {
			d, err = time.Duration(n)*time.Second, nil
		}
		if err != nil || d < time.Second || d > MaxWait {
			jsonError(w, http.StatusBadRequest, "timeout must be 1s to "+MaxWait.String()+", such as 60s")
			return
		}
		timeout = d
	}
	until := r.URL.Query().Get("until")
	switch until {
	case "":
		until = deploy.WaitEnd
	case deploy.WaitEnd, deploy.WaitLive, deploy.WaitReady:
	default:
		jsonError(w, http.StatusBadRequest, "until must be ready, live or end")
		return
	}
	if _, ok := s.deployment(w, r, c); !ok {
		return
	}
	d, err := s.Deploys.Wait(r.Context(), r.PathValue("id"), timeout, until)
	if r.Context().Err() != nil {
		return // the caller went away
	}
	if err != nil {
		deployError(w, d, err)
		return
	}
	writeJSON(w, c.view(d))
}

var deployStates = []string{deploy.Running, deploy.Done, deploy.Failed, deploy.Expired}

func (s *Server) listDeployments(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := deploy.Filter{Limit: 50, State: q.Get("state")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			jsonError(w, http.StatusBadRequest, "limit must be 1 to 500")
			return
		}
		f.Limit = n
	}
	if f.State != "" && !slices.Contains(deployStates, f.State) {
		jsonError(w, http.StatusBadRequest, "state must be running, done, failed or expired")
		return
	}
	target := q.Get("target")
	switch {
	case target != "" && c.reader != nil && !c.reader.MayTarget(target):
		jsonError(w, http.StatusForbidden, "this read token may not read the deployments of "+target)
		return
	case target != "":
		f.Targets = []string{target}
	case c.reader != nil:
		f.Targets = c.reader.Targets
	}
	list, err := s.Deploys.Find(f)
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	if c.reader != nil {
		windows := make([]windowView, len(list))
		for i, d := range list {
			windows[i] = windowOf(d)
		}
		writeJSON(w, map[string]any{"deployments": windows})
		return
	}
	learned, err := s.Deploys.Learn(target)
	if err != nil {
		deployError(w, deploy.Deployment{}, err)
		return
	}
	writeJSON(w, map[string]any{"deployments": list, "learned": learned})
}

// hostDeployments lists the deployment windows that covered a source, for shading its charts.
func (s *Server) hostDeployments(w http.ResponseWriter, r *http.Request) {
	if s.Deploys == nil {
		writeJSON(w, map[string]any{"deployments": []any{}})
		return
	}
	now := s.now()
	end, err := parseTime(r.URL.Query().Get("end"), now, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	start, err := parseTime(r.URL.Query().Get("start"), end.Add(-time.Hour), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	windows, err := s.Deploys.Windows(r.PathValue("source"), start.UnixMilli(), end.UnixMilli())
	respond(w, map[string]any{"deployments": windows}, err)
}
