package api

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Limits on the JSON push API, per token.
const (
	PushMaxSeries    = 500
	PushPerSecond    = 50
	pushBurst        = 100
	pushMaxPerSample = 1000
)

// pushLimits tracks, per token, the series it has pushed and a bucket of samples it may still push.
type pushLimits struct {
	mu     sync.Mutex
	series map[string]map[string]bool
	tokens map[string]float64
	filled map[string]time.Time
	seq    map[string]uint64
}

func (p *pushLimits) init() {
	if p.series == nil {
		p.series, p.tokens, p.filled, p.seq = map[string]map[string]bool{}, map[string]float64{}, map[string]time.Time{}, map[string]uint64{}
	}
}

// admit takes n samples with the given series keys from token id's allowance, or says why not.
func (p *pushLimits) admit(id string, keys []string, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.init()
	if _, ok := p.filled[id]; !ok {
		p.tokens[id], p.filled[id] = pushBurst, now
	}
	p.tokens[id] = math.Min(pushBurst, p.tokens[id]+now.Sub(p.filled[id]).Seconds()*PushPerSecond)
	p.filled[id] = now
	if float64(len(keys)) > p.tokens[id] {
		return fmt.Sprintf("over %d samples a second for this token; slow down", PushPerSecond)
	}
	known := p.series[id]
	if known == nil {
		known = map[string]bool{}
		p.series[id] = known
	}
	added := 0
	for _, k := range keys {
		if !known[k] {
			added++
		}
	}
	if len(known)+added > PushMaxSeries {
		return fmt.Sprintf("over %d series for this token", PushMaxSeries)
	}
	for _, k := range keys {
		known[k] = true
	}
	p.tokens[id] -= float64(len(keys))
	return ""
}

// next is a seq for a JSON push: the clock in nanoseconds, never below the last one, so it climbs across
// collector restarts too.
func (p *pushLimits) next(source string, now time.Time) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.init()
	seq := max(uint64(now.UnixNano()), p.seq[source]+1)
	p.seq[source] = seq
	return seq
}

type jsonSample struct {
	Metric string            `json:"metric"`
	Labels map[string]string `json:"labels"`
	Type   string            `json:"type"`
	Value  *float64          `json:"value"`
	TS     *float64          `json:"ts"` // unix seconds; now when absent
}

// push takes JSON samples from apps that do not run the agent, with a source token for that source.
func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source  string       `json:"source"`
		Samples []jsonSample `json:"samples"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"source": ..., "samples": [{"metric", "labels", "type", "value", "ts"}]}`, http.StatusBadRequest)
		return
	}
	tok, err := s.Auth.CheckPush(bearer(r), body.Source)
	switch {
	case errors.Is(err, auth.ErrForbidden):
		http.Error(w, "this token may not push for "+body.Source, http.StatusForbidden)
		return
	case err != nil:
		http.Error(w, "push token unknown or revoked", http.StatusUnauthorized)
		return
	}
	if len(body.Samples) == 0 || len(body.Samples) > pushMaxPerSample {
		http.Error(w, fmt.Sprintf("send 1 to %d samples", pushMaxPerSample), http.StatusBadRequest)
		return
	}
	now := s.now()
	batch := &pb.Batch{Seq: s.pushLimits.next(body.Source, now)}
	keys := make([]string, 0, len(body.Samples))
	for i, smp := range body.Samples {
		if smp.Value == nil {
			http.Error(w, fmt.Sprintf("sample %d has no value", i), http.StatusBadRequest)
			return
		}
		kind := pb.Kind_KIND_GAUGE
		switch smp.Type {
		case "", "gauge":
		case "counter":
			kind = pb.Kind_KIND_COUNTER
		default:
			http.Error(w, fmt.Sprintf("sample %d: type must be gauge or counter", i), http.StatusBadRequest)
			return
		}
		ts := now.UnixMilli()
		if smp.TS != nil {
			ts = int64(*smp.TS * 1000)
		}
		names := make([]string, 0, len(smp.Labels))
		for k := range smp.Labels {
			names = append(names, k)
		}
		slices.Sort(names)
		series := &pb.Series{Metric: smp.Metric, Kind: kind, TimestampsMs: []int64{ts}, Values: []float64{*smp.Value}}
		key := smp.Metric
		for _, k := range names {
			series.Labels = append(series.Labels, &pb.Label{Name: k, Value: smp.Labels[k]})
			key += " " + k + "=" + smp.Labels[k]
		}
		batch.Series = append(batch.Series, series)
		keys = append(keys, key)
	}
	if err := wire.ValidateBatch(batch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if why := s.pushLimits.admit(tok.ID, keys, now); why != "" {
		w.Header().Set("Retry-After", "1")
		http.Error(w, why, http.StatusTooManyRequests)
		return
	}
	if why := s.overLimit(body.Source); why != "" {
		w.Header().Set("Retry-After", "60")
		http.Error(w, why, http.StatusTooManyRequests)
		return
	}
	resp, err := s.Store.Ingest(r.Context(), &pb.PushRequest{Source: body.Source, Stream: "json-push", Batches: []*pb.Batch{batch}})
	if err == nil {
		err = s.retire(body.Source, "")
	}
	if err != nil {
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"stored": resp.SamplesStored, "rejected": resp.SamplesRejected, "refused_series": resp.RefusedSeries})
}

func (s *Server) newAppToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		http.Error(w, `want {"name": ...}`, http.StatusBadRequest)
		return
	}
	token, err := s.Auth.CreateAppToken(person(r).Email, body.Name)
	if err != nil {
		http.Error(w, err.Error(), claimStatus(err))
		return
	}
	writeJSON(w, map[string]string{"token": token, "source": body.Name})
}

// setGroup changes a group's settings: {"on_demand": true} for hosts that start and stop as needed.
func (s *Server) setGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OnDemand *bool `json:"on_demand"`
	}
	if err := readJSON(r, &body); err != nil || body.OnDemand == nil {
		http.Error(w, `want {"on_demand": true or false}`, http.StatusBadRequest)
		return
	}
	name := r.PathValue("name")
	if err := s.Auth.SetOnDemand(person(r).Email, name, *body.OnDemand); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"name": name, "on_demand": *body.OnDemand})
}

// knownSource finds a source by name among those that have pushed.
func (s *Server) knownSource(name string) (store.Source, bool) {
	for _, src := range s.Store.Sources() {
		if src.Name == name {
			return src, true
		}
	}
	return store.Source{}, false
}

// setSource changes one source's settings: {"must_stay": true} for a host that should never stop. It is
// then never retired, and its going missing is an alarm (alarm.MustStayRule).
func (s *Server) setSource(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MustStay *bool `json:"must_stay"`
	}
	if err := readJSON(r, &body); err != nil || body.MustStay == nil {
		http.Error(w, `want {"must_stay": true or false}`, http.StatusBadRequest)
		return
	}
	name := r.PathValue("source")
	if _, ok := s.knownSource(name); !ok || name == alarm.ProbeSource {
		http.Error(w, "no such source", http.StatusNotFound)
		return
	}
	if err := s.Auth.SetMustStay(person(r).Email, name, *body.MustStay); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"source": name, "must_stay": *body.MustStay})
}

// takeOff retires a source that has stopped for good without a goodbye, as a goodbye would have: its
// absence alarm ends with no email, and its next push brings it back. A source already retired stays as it
// is (already is true). Never one marked as must stay up, and one that pushed within LateWithin only with
// force. Otherwise it answers with the status code and why.
func (s *Server) takeOff(name, reason string, force bool) (x store.Retirement, already bool, code int, why string) {
	src, ok := s.knownSource(name)
	if !ok || name == alarm.ProbeSource || s.Retired == nil {
		return x, false, http.StatusNotFound, "no such source"
	}
	if must, err := s.Auth.MustStay(); err != nil {
		return x, false, http.StatusInternalServerError, err.Error()
	} else if must[name] {
		return x, false, http.StatusConflict, name + " is marked as must stay up; unmark it first"
	}
	if x, ok := s.Retired.All()[name]; ok {
		return x, true, 0, ""
	}
	if !force && s.now().Sub(time.UnixMilli(src.LastPush)) <= LateWithin {
		return x, false, http.StatusConflict, name + " is still reporting; only a host that is down can be removed"
	}
	if err := s.Retired.Retire(name, reason, s.now()); err != nil {
		return x, false, http.StatusInternalServerError, err.Error()
	}
	return s.Retired.All()[name], false, 0, ""
}

// removeSource takes a host that is down off the fleet from its page, for an admin.
func (s *Server) removeSource(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("source")
	x, already, code, why := s.takeOff(name, store.RetiredRemoved, false)
	if code != 0 {
		http.Error(w, why, code)
		return
	}
	if !already {
		s.Auth.Audit(person(r).Email, "source removed", name+" taken off the fleet while down")
	}
	writeJSON(w, map[string]any{"source": name, "reason": x.Reason})
}

// retireReasons are the reasons a deploy tool or an admin may retire a source for.
var retireReasons = map[string]bool{store.RetiredReplaced: true, store.RetiredRemoved: true}

// retireSource is removeSource for a deploy tool, which holds a deploy token and has just stopped the
// host itself: {"reason": "replaced" (the default) or "removed", "force": true}. force retires a host
// that pushed within LateWithin, as one terminated a moment ago did.
func (s *Server) retireSource(w http.ResponseWriter, r *http.Request) {
	c, ok := s.deployCaller(w, r, true)
	if !ok {
		return
	}
	body := struct {
		Reason string `json:"reason"`
		Force  bool   `json:"force"`
	}{Reason: store.RetiredReplaced}
	if err := readJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		jsonError(w, http.StatusBadRequest, `want {"reason": "replaced" or "removed", "force": true or false}, or no body`)
		return
	}
	if !retireReasons[body.Reason] {
		jsonError(w, http.StatusBadRequest, "reason must be "+store.RetiredReplaced+" or "+store.RetiredRemoved)
		return
	}
	name := r.PathValue("source")
	x, already, code, why := s.takeOff(name, body.Reason, body.Force)
	if code != 0 {
		jsonError(w, code, why)
		return
	}
	if !already {
		s.Auth.Audit(c.actor, "source retired", name+" taken off the fleet: "+x.Reason)
	}
	writeJSON(w, map[string]any{"source": name, "reason": x.Reason, "at_ms": x.At, "already": already})
}

// addEvent takes an annotation from a source's token or from a signed-in admin.
func (s *Server) addEvent(w http.ResponseWriter, r *http.Request) {
	var e events.Event
	if err := readJSON(r, &e); err != nil || s.Events == nil {
		http.Error(w, `want {"source": ..., "title": ..., "text": ..., "at_ms": ...}`, http.StatusBadRequest)
		return
	}
	if b := bearer(r); b != "" {
		tok, err := s.Auth.CheckPush(b, e.Source)
		if err != nil {
			http.Error(w, "token unknown, revoked, or not for "+e.Source, http.StatusForbidden)
			return
		}
		e.CreatedBy = "token " + tok.ID
	} else {
		p := s.adminFromCookie(w, r)
		if p == nil {
			return
		}
		e.CreatedBy = p.Email
	}
	id, err := s.Events.Add(e)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id})
}

// adminFromCookie checks what signedIn(true, ...) checks, for a handler that also takes bearer tokens.
func (s *Server) adminFromCookie(w http.ResponseWriter, r *http.Request) *auth.Person {
	if r.Header.Get("Origin") != s.Origin {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		http.Error(w, "sign in or send a token", http.StatusUnauthorized)
		return nil
	}
	p, err := s.Auth.Session(c.Value)
	if err != nil {
		http.Error(w, "sign in or send a token", http.StatusUnauthorized)
		return nil
	}
	if p.Role != auth.Admin {
		http.Error(w, "admins only", http.StatusForbidden)
		return nil
	}
	return p
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		writeJSON(w, map[string]any{"events": []any{}})
		return
	}
	q := r.URL.Query()
	now := s.now()
	end, err := parseTime(q.Get("end"), now, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	start, err := parseTime(q.Get("start"), end.Add(-24*time.Hour), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	list, err := s.Events.List(q.Get("source"), start.UnixMilli(), end.UnixMilli())
	respond(w, map[string]any{"events": list}, err)
}

// metrics lists what a source has pushed in the last day beyond the host and container groups, so the
// host page can chart app metrics.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	names, err := s.Store.MetricNames(r.Context(), r.PathValue("source"), now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var out []string
	for _, n := range names {
		if !strings.HasPrefix(n, "host.") && !strings.HasPrefix(n, "container.") && !strings.HasPrefix(n, "watchtower.") {
			out = append(out, n)
		}
	}
	writeJSON(w, map[string]any{"metrics": out})
}
