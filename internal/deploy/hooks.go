package deploy

// Deploy hooks (docs/deploy-hooks.md). An admin registers a URL for a target; each window opened for that
// target calls it with deployment.starting, signed with the hook's secret, and the window is not ready until
// every hook has answered or timed out. The deploy tool waits for ready (Wait with WaitReady) before it
// restarts anything, so the service has told its front ends first. deployment.live and deployment.ended
// follow without being waited on.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// What a hook does when it is not answered in time.
const (
	// HookProceed counts an unanswered hook as done: the window is ready all the same.
	HookProceed = "proceed"
	// HookHold names an unanswered hook in the window's hooks_failed, for the deploy tool to decide on.
	HookHold = "hold"
)

const (
	DefaultHookTimeout = 30 * time.Second
	MaxHookTimeout     = 300 * time.Second
	MaxHooksPerTarget  = 10
	// hookRetryEvery is how often a hook that could not be reached is tried again, within its timeout.
	hookRetryEvery = 2 * time.Second
	// hookBodyLimit is the most of a hook's answer read.
	hookBodyLimit = 64 << 10
	// hookGrace is how long past a window's longest hook timeout Tick waits before it counts calls still
	// pending as lost, such as when the collector restarted while it waited.
	hookGrace = 30 * time.Second
	// announceTries and announceTimeout bound the calls of deployment.live and deployment.ended.
	announceTries   = 3
	announceTimeout = 10 * time.Second
)

// States of one call of a hook for a window.
const (
	CallPending     = "pending"
	CallAnswered    = "answered"
	CallRefused     = "refused"
	CallUnreachable = "unreachable"
	CallLost        = "lost"
)

// The events a hook hears.
const (
	EventStarting = "deployment.starting"
	EventLive     = "deployment.live"
	EventEnded    = "deployment.ended"
	EventTest     = "deployment.test"
)

// Hook is a registered hook, without its secret, which is shown once when it is made.
type Hook struct {
	ID             string `json:"id"`
	Target         string `json:"target"`
	URL            string `json:"url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OnTimeout      string `json:"on_timeout"`
	CreatedMs      int64  `json:"created_ms"`
	CreatedBy      string `json:"created_by"`

	secret string
}

// HookRequest registers a hook. A zero TimeoutSeconds is DefaultHookTimeout; an empty OnTimeout is HookProceed.
type HookRequest struct {
	Target         string `json:"target"`
	URL            string `json:"url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OnTimeout      string `json:"on_timeout"`
}

// HookCall is how one hook answered a window's deployment.starting.
type HookCall struct {
	HookID         string `json:"hook_id"`
	URL            string `json:"url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OnTimeout      string `json:"on_timeout"`
	State          string `json:"state"`
	Status         *int   `json:"status"`
	Detail         string `json:"detail"`
	TookMs         *int64 `json:"took_ms"`
}

// HookWindow is what a hook is told of a window: what a read token sees, never its scope, notes, who opened
// it, or any token.
type HookWindow struct {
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
}

// WindowOf is d as a hook or a read token sees it.
func WindowOf(d Deployment) HookWindow {
	return HookWindow{ID: d.ID, Target: d.Target, State: d.State, StartedMs: d.StartedMs, EstimateSeconds: d.EstimateSeconds,
		DeadlineMs: d.DeadlineMs, LiveMs: d.LiveMs, EndedMs: d.EndedMs, Outcome: d.Outcome, Version: d.Version}
}

// hookBody is the JSON a hook is sent.
type hookBody struct {
	Event      string      `json:"event"`
	Target     string      `json:"target"`
	Deployment *HookWindow `json:"deployment,omitempty"`
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// CheckHookURL says whether u may be a hook's URL: HTTPS, or plain HTTP when allowHTTP, with a host and no
// user or password in it.
func CheckHookURL(u string, allowHTTP bool) error {
	if len(u) > 2000 {
		return ErrInvalid{"url may be at most 2000 bytes"}
	}
	p, err := url.Parse(u)
	switch {
	case err != nil || p.Host == "" || p.Hostname() == "":
		return ErrInvalid{"url must be a full URL, such as https://app.example.com/hooks/watchtower"}
	case p.User != nil:
		return ErrInvalid{"url may not hold a user or password; the hook's secret signs each call"}
	case p.Fragment != "":
		return ErrInvalid{"url may not hold a fragment"}
	case p.Scheme == "https":
		return nil
	case p.Scheme == "http" && allowHTTP:
		return nil
	case p.Scheme == "http":
		return ErrInvalid{"url must be https; plain http only to a private address, on a collector run with --deploy-hooks-private"}
	default:
		return ErrInvalid{"url must be https"}
	}
}

// AddHook registers a hook for a target in db and returns it with its secret, which is not shown again.
// allowHTTP lets the URL be plain HTTP. The admin command and the API both make hooks through it.
func AddHook(db *sql.DB, now time.Time, actor string, req HookRequest, allowHTTP bool) (Hook, string, error) {
	if !targetRE.MatchString(req.Target) {
		return Hook{}, "", ErrInvalid{"target must be 1 to 100 lower-case letters, digits, dots, dashes or underscores"}
	}
	if err := CheckHookURL(req.URL, allowHTTP); err != nil {
		return Hook{}, "", err
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if req.TimeoutSeconds == 0 {
		timeout = DefaultHookTimeout
	}
	if timeout < time.Second || timeout > MaxHookTimeout {
		return Hook{}, "", ErrInvalid{fmt.Sprintf("timeout_seconds must be 1 to %d", int(MaxHookTimeout/time.Second))}
	}
	onTimeout := req.OnTimeout
	if onTimeout == "" {
		onTimeout = HookProceed
	}
	if onTimeout != HookProceed && onTimeout != HookHold {
		return Hook{}, "", ErrInvalid{"on_timeout must be proceed or hold"}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM deploy_hooks WHERE target = ?`, req.Target).Scan(&n); err != nil {
		return Hook{}, "", err
	}
	if n >= MaxHooksPerTarget {
		return Hook{}, "", ErrInvalid{fmt.Sprintf("a target may have at most %d hooks", MaxHooksPerTarget)}
	}
	h := Hook{ID: "hook_" + randomHex(8), Target: req.Target, URL: req.URL, TimeoutSeconds: int(timeout / time.Second),
		OnTimeout: onTimeout, CreatedMs: now.UnixMilli(), CreatedBy: actor, secret: "whs_" + randomHex(32)}
	_, err := db.Exec(`INSERT INTO deploy_hooks (id, target, url, secret, timeout_seconds, on_timeout, created, created_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.Target, h.URL, h.secret, h.TimeoutSeconds, h.OnTimeout, h.CreatedMs, h.CreatedBy)
	if err != nil {
		return Hook{}, "", err
	}
	return h, h.secret, nil
}

// ListHooks lists the hooks of a target, or of every target when target is empty, by target and age.
func ListHooks(db *sql.DB, target string) ([]Hook, error) {
	q := `SELECT id, target, url, secret, timeout_seconds, on_timeout, created, created_by FROM deploy_hooks`
	var args []any
	if target != "" {
		q += ` WHERE target = ?`
		args = append(args, target)
	}
	rows, err := db.Query(q+` ORDER BY target, created, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Hook{}
	for rows.Next() {
		var h Hook
		if err := rows.Scan(&h.ID, &h.Target, &h.URL, &h.secret, &h.TimeoutSeconds, &h.OnTimeout, &h.CreatedMs, &h.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// DeleteHook removes a hook. Windows already waiting on it still finish their call.
func DeleteHook(db *sql.DB, id string) (Hook, error) {
	hooks, err := ListHooks(db, "")
	if err != nil {
		return Hook{}, err
	}
	for _, h := range hooks {
		if h.ID == id {
			_, err := db.Exec(`DELETE FROM deploy_hooks WHERE id = ?`, id)
			return h, err
		}
	}
	return Hook{}, ErrNotFound
}

// AddHook registers a hook on this collector, which takes plain HTTP only with HooksPrivate.
func (s *Service) AddHook(actor string, req HookRequest) (Hook, string, error) {
	return AddHook(s.DB, s.now(), actor, req, s.HooksPrivate)
}

// Hooks lists the hooks of a target, or every one when target is empty.
func (s *Service) Hooks(target string) ([]Hook, error) { return ListHooks(s.DB, target) }

// DeleteHook removes a hook.
func (s *Service) DeleteHook(id string) (Hook, error) { return DeleteHook(s.DB, id) }

// TestHook sends a hook deployment.test, once, and says how it answered.
func (s *Service) TestHook(ctx context.Context, id string) (HookCall, error) {
	hooks, err := s.Hooks("")
	if err != nil {
		return HookCall{}, err
	}
	for _, h := range hooks {
		if h.ID != id {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, time.Duration(h.TimeoutSeconds)*time.Second)
		defer cancel()
		body, _ := json.Marshal(hookBody{Event: EventTest, Target: h.Target})
		began := time.Now()
		status, err := s.send(ctx, h, EventTest, "dlv_"+randomHex(8), body)
		return callResult(h, status, err, time.Since(began)), nil
	}
	return HookCall{}, ErrNotFound
}

// callResult is a call's outcome: answered on 2xx, refused on any other answer, unreachable on none.
func callResult(h Hook, status int, err error, took time.Duration) HookCall {
	c := HookCall{HookID: h.ID, URL: h.URL, TimeoutSeconds: h.TimeoutSeconds, OnTimeout: h.OnTimeout}
	ms := took.Milliseconds()
	c.TookMs = &ms
	switch {
	case err != nil:
		c.State, c.Detail = CallUnreachable, err.Error()
	case status >= 200 && status < 300:
		c.State, c.Status, c.Detail = CallAnswered, &status, "HTTP "+strconv.Itoa(status)
	default:
		c.State, c.Status, c.Detail = CallRefused, &status, "HTTP "+strconv.Itoa(status)
	}
	return c
}

// cgnat is the shared address space carriers and some VPNs use, private in all but name.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")
var thisNetwork = netip.MustParsePrefix("0.0.0.0/8")

// checkHookAddr says whether a hook may be called at ip. Link-local addresses (cloud metadata among them),
// multicast and unspecified ones never; loopback and private ones only with private.
func checkHookAddr(ip netip.Addr, private bool) error {
	ip = ip.Unmap()
	switch {
	case !ip.IsValid(), ip.IsUnspecified(), thisNetwork.Contains(ip), ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(),
		ip.IsInterfaceLocalMulticast(), ip.IsMulticast():
		return fmt.Errorf("hook address %s is never called", ip)
	case !private && (ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip)):
		return fmt.Errorf("hook address %s is private; the collector calls private addresses only with --deploy-hooks-private", ip)
	}
	return nil
}

// newHookClient calls hooks: it checks each address it connects to (after DNS, so a name cannot lead it
// somewhere it would refuse), uses no proxy and follows no redirect.
func newHookClient(private bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		return checkHookAddr(ip, private)
	}}
	return &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns: 10, IdleConnTimeout: 90 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *Service) hookClient() *http.Client {
	s.hookOnce.Do(func() {
		if s.HookClient == nil {
			s.HookClient = newHookClient(s.HooksPrivate)
		}
	})
	return s.HookClient
}

// Sign is the Watchtower-Signature of body sent at t with secret: t=<unix seconds>,v1=<hex HMAC-SHA256 of
// "<t>.<body>">. A service checks it with the same function, or its own language's HMAC.
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// send makes one call of a hook and gives its status, or the error when it got no answer.
func (s *Service) send(ctx context.Context, h Hook, event, delivery string, body []byte) (int, error) {
	if strings.HasPrefix(h.URL, "http:") && !s.HooksPrivate {
		return 0, errors.New("plain http needs a collector run with --deploy-hooks-private")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Watchtower-Hooks")
	req.Header.Set("Watchtower-Event", event)
	req.Header.Set("Watchtower-Delivery", delivery)
	// The signature's time is the wall clock's, which the service compares with its own.
	req.Header.Set("Watchtower-Signature", Sign(h.secret, time.Now(), body))
	resp, err := s.hookClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, hookBodyLimit))
	return resp.StatusCode, nil
}

// callUntil calls a hook until it answers or ctx ends, trying again every hookRetryEvery while it cannot
// be reached. Any answer, 2xx or not, ends it.
func (s *Service) callUntil(ctx context.Context, h Hook, event, delivery string, body []byte) (int, error) {
	for {
		status, err := s.send(ctx, h, event, delivery, body)
		if err == nil {
			return status, nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, fmt.Errorf("no answer in %ds: %w", h.TimeoutSeconds, err)
			}
			return 0, err
		case <-time.After(hookRetryEvery):
		}
	}
}

// startHooks records a pending call of every hook for d and calls them in the background; when all have
// answered or timed out, the window is ready.
func (s *Service) startHooks(d Deployment, hooks []Hook) []HookCall {
	pending := make([]HookCall, len(hooks))
	for i, h := range hooks {
		pending[i] = HookCall{HookID: h.ID, URL: h.URL, TimeoutSeconds: h.TimeoutSeconds, OnTimeout: h.OnTimeout, State: CallPending}
		if _, err := s.DB.Exec(`INSERT INTO deployment_hook_calls (deployment_id, hook_id, url, timeout_seconds, on_timeout, state) VALUES (?, ?, ?, ?, ?, ?)`,
			d.ID, h.ID, h.URL, h.TimeoutSeconds, h.OnTimeout, CallPending); err != nil {
			s.logger().Error("deploy hook call", "deployment", d.ID, "hook", h.ID, "err", err)
		}
	}
	w := WindowOf(d)
	body, _ := json.Marshal(hookBody{Event: EventStarting, Target: d.Target, Deployment: &w})
	s.hookWG.Add(1)
	go func() {
		defer s.hookWG.Done()
		var wg sync.WaitGroup
		for _, h := range hooks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(h.TimeoutSeconds)*time.Second)
				defer cancel()
				began := time.Now()
				status, err := s.callUntil(ctx, h, EventStarting, "dlv_"+randomHex(8), body)
				c := callResult(h, status, err, time.Since(began))
				if _, err := s.DB.Exec(`UPDATE deployment_hook_calls SET state = ?, status = ?, detail = ?, took_ms = ? WHERE deployment_id = ? AND hook_id = ? AND state = ?`,
					c.State, c.Status, c.Detail, c.TookMs, d.ID, h.ID, CallPending); err != nil {
					s.logger().Error("deploy hook call", "deployment", d.ID, "hook", h.ID, "err", err)
				}
				if c.State != CallAnswered {
					s.logger().Warn("deploy hook not answered", "deployment", d.ID, "target", d.Target, "hook", h.ID, "detail", c.Detail)
				}
			}()
		}
		wg.Wait()
		s.resolveHooks(d.ID)
	}()
	return pending
}

// WaitHooks waits for every call of hooks started so far to finish, for tests and a clean shutdown.
func (s *Service) WaitHooks() { s.hookWG.Wait() }

// calls lists the hook calls of the windows ids, by window.
func (s *Service) calls(ids []string) (map[string][]HookCall, error) {
	out := map[string][]HookCall{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.DB.Query(`SELECT deployment_id, hook_id, url, timeout_seconds, on_timeout, state, status, detail, took_ms FROM deployment_hook_calls
		WHERE deployment_id IN (?`+strings.Repeat(`, ?`, len(ids)-1)+`) ORDER BY deployment_id, hook_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var c HookCall
		var status, took sql.NullInt64
		if err := rows.Scan(&id, &c.HookID, &c.URL, &c.TimeoutSeconds, &c.OnTimeout, &c.State, &status, &c.Detail, &took); err != nil {
			return nil, err
		}
		if status.Valid {
			v := int(status.Int64)
			c.Status = &v
		}
		if took.Valid {
			c.TookMs = &took.Int64
		}
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// resolveHooks makes window id ready: calls still pending are lost, and the hold hooks not answered are
// its hooks_failed. A window already ready is left as it is.
func (s *Service) resolveHooks(id string) {
	if _, err := s.DB.Exec(`UPDATE deployment_hook_calls SET state = ?, detail = 'the collector stopped waiting for it, such as by restarting' WHERE deployment_id = ? AND state = ?`,
		CallLost, id, CallPending); err != nil {
		s.logger().Error("deploy hook calls", "deployment", id, "err", err)
	}
	all, err := s.calls([]string{id})
	if err != nil {
		s.logger().Error("deploy hook calls", "deployment", id, "err", err)
	}
	var failed, missed []string
	answered := 0
	for _, c := range all[id] {
		switch {
		case c.State == CallAnswered:
			answered++
		case c.OnTimeout == HookHold:
			failed = append(failed, c.HookID)
		default:
			missed = append(missed, c.HookID)
		}
	}
	res, err := s.DB.Exec(`UPDATE deployments SET ready = ?, hooks_failed = ? WHERE id = ? AND ready IS NULL`, s.now().UnixMilli(), strings.Join(failed, ","), id)
	if err != nil {
		s.logger().Error("deployment ready", "deployment", id, "err", err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return
	}
	d, err := s.Get(id)
	if err != nil {
		s.logger().Error("deployment ready", "deployment", id, "err", err)
		return
	}
	detail := fmt.Sprintf("%d of %d hooks answered", answered, len(all[id]))
	if len(missed) > 0 {
		detail += "; went ahead without " + strings.Join(missed, ", ")
	}
	if len(failed) > 0 {
		detail += "; not answered, left to the deploy tool: " + strings.Join(failed, ", ")
	}
	if d.State != Running {
		s.notify()
		return
	}
	s.record(d, "ready", detail)
}

// tickHooks makes ready the running windows whose hooks have had their time and more, which a restart of
// the collector left waiting.
func (s *Service) tickHooks() error {
	waiting, err := s.query(`SELECT `+columns+` FROM deployments WHERE state = ? AND ready IS NULL`, Running)
	if err != nil {
		return err
	}
	now := s.now()
	for _, d := range waiting {
		longest := 0
		for _, c := range d.Hooks {
			longest = max(longest, c.TimeoutSeconds)
		}
		if now.Before(time.UnixMilli(d.StartedMs).Add(time.Duration(longest)*time.Second + hookGrace)) {
			continue
		}
		s.resolveHooks(d.ID)
	}
	return nil
}

// announce tells the target's hooks of a window's live or end, without waiting on them: each is tried a few
// times and then dropped.
func (s *Service) announce(d Deployment, event string) {
	hooks, err := s.Hooks(d.Target)
	if err != nil {
		s.logger().Error("deploy hooks", "target", d.Target, "err", err)
		return
	}
	if len(hooks) == 0 {
		return
	}
	w := WindowOf(d)
	body, _ := json.Marshal(hookBody{Event: event, Target: d.Target, Deployment: &w})
	for _, h := range hooks {
		s.hookWG.Add(1)
		go func() {
			defer s.hookWG.Done()
			delivery := "dlv_" + randomHex(8)
			for try := range announceTries {
				ctx, cancel := context.WithTimeout(context.Background(), announceTimeout)
				status, err := s.send(ctx, h, event, delivery, body)
				cancel()
				if err == nil && status >= 200 && status < 300 {
					return
				}
				if try < announceTries-1 {
					time.Sleep(hookRetryEvery)
				}
			}
			s.logger().Warn("deploy hook not answered", "deployment", d.ID, "event", event, "hook", h.ID)
		}()
	}
}
