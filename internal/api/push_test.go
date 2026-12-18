package api_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// bearerDo sends a JSON body with a bearer token and no cookie, as an app would with curl.
func bearerDo(t *testing.T, method, url, token string, body any) (int, string) {
	t.Helper()
	c := &http.Client{Transport: bearerTransport{token}}
	return do(t, c, method, url, "", body)
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	r.Header.Set("Content-Type", "application/json")
	return http.DefaultTransport.RoundTrip(r)
}

func TestJSONPushShowsInQueries(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/app-tokens", "", map[string]string{"name": "agents-api"})
	if code != 200 {
		t.Fatalf("app token: %d %s", code, body)
	}
	token := body[strings.Index(body, `"token":"`)+9:]
	token = token[:strings.Index(token, `"`)]

	push := map[string]any{"source": "agents-api", "samples": []map[string]any{
		{"metric": "agents.queue.depth", "labels": map[string]string{"queue": "runner"}, "type": "gauge", "value": 3},
		{"metric": "agents.gateway.spend_microusd", "labels": map[string]string{"provider": "anthropic"}, "type": "counter", "value": 81234000},
	}}
	code, body = bearerDo(t, "POST", h.URL+"/api/v1/push", token, push)
	if code != 200 || !strings.Contains(body, `"stored":2`) {
		t.Fatalf("push: %d %s", code, body)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	_, q := do(t, viewer, "GET", h.URL+"/api/v1/query?metric=agents.queue.depth&source=agents-api&label.queue=runner&start=5m", "", nil)
	if !strings.Contains(q, `"queue":"runner"`) || !strings.Contains(q, `,3]`) {
		t.Errorf("query after push: %s", q)
	}
	counters, _ := h.Store.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.KindLabel, "counter"), labels.MustNewMatcher(labels.MatchEqual, "source", "agents-api"))
	if len(counters) != 1 || counters[0].Labels.Get(store.NameLabel) != "agents.gateway.spend_microusd" {
		t.Errorf("counters stored = %v, want only the spend metric marked as a counter", counters)
	}
	_, m := do(t, viewer, "GET", h.URL+"/api/v1/hosts/agents-api/metrics", "", nil)
	if !strings.Contains(m, "agents.queue.depth") || !strings.Contains(m, "agents.gateway.spend_microusd") {
		t.Errorf("metrics = %s", m)
	}

	for name, c := range map[string]struct {
		body any
		want int
	}{
		"another source": {map[string]any{"source": "other", "samples": []map[string]any{{"metric": "m", "value": 1}}}, http.StatusForbidden},
		"bad type":       {map[string]any{"source": "agents-api", "samples": []map[string]any{{"metric": "m", "type": "histogram", "value": 1}}}, http.StatusBadRequest},
		"no value":       {map[string]any{"source": "agents-api", "samples": []map[string]any{{"metric": "m"}}}, http.StatusBadRequest},
		"reserved label": {map[string]any{"source": "agents-api", "samples": []map[string]any{{"metric": "m", "labels": map[string]string{"source": "x"}, "value": 1}}}, http.StatusBadRequest},
	} {
		if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, c.body); code != c.want {
			t.Errorf("%s: %d %s, want %d", name, code, body, c.want)
		}
	}
	if code, _ := bearerDo(t, "POST", h.URL+"/api/v1/push", "wtt_nope", push); code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d", code)
	}
	secret := map[string]any{"source": "agents-api", "samples": []map[string]any{{"metric": "m", "labels": map[string]string{"key": "sk-ant-api03-0123456789"}, "value": 1}}}
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, secret); code != 200 || !strings.Contains(body, `"refused_series":1`) {
		t.Errorf("secret label: %d %s", code, body)
	}
}

func TestJSONPushLimits(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	token, _ := h.Auth.CreateAppToken("test", "app")
	samples := func(n, offset int) map[string]any {
		var s []map[string]any
		for i := range n {
			s = append(s, map[string]any{"metric": "m", "labels": map[string]string{"i": fmt.Sprint(offset + i)}, "value": 1})
		}
		return map[string]any{"source": "app", "samples": s}
	}
	// The bucket holds 100 samples; a push of 101 is refused whole.
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, samples(api.PushPerSecond*2+1, 0)); code != http.StatusTooManyRequests || !strings.Contains(body, "samples a second") {
		t.Errorf("101 samples at once: %d %s", code, body)
	}
	// Series: 500 fit across pushes paced under the rate; the 501st is refused.
	h.API.Now = nil
	sent := 0
	for sent < api.PushMaxSeries {
		code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, samples(50, sent))
		if code == http.StatusTooManyRequests && strings.Contains(body, "a second") {
			continue // the bucket refills at 50 a second
		}
		if code != 200 {
			t.Fatalf("after %d series: %d %s", sent, code, body)
		}
		sent += 50
	}
	for {
		code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, samples(1, sent))
		if code == http.StatusTooManyRequests && strings.Contains(body, "a second") {
			continue
		}
		if code != http.StatusTooManyRequests || !strings.Contains(body, "500 series") {
			t.Errorf("series 501: %d %s", code, body)
		}
		break
	}
}

func TestEvents(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	token, _ := h.Auth.CreateAppToken("test", "agents-api")
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/events", token, map[string]any{"source": "agents-api", "title": "deploy 1.4.2"}); code != 200 {
		t.Fatalf("event by token: %d %s", code, body)
	}
	if code, _ := bearerDo(t, "POST", h.URL+"/api/v1/events", token, map[string]any{"source": "web-1", "title": "x"}); code != http.StatusForbidden {
		t.Errorf("event for another source: %d", code)
	}
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/events", "", map[string]any{"source": "web-1", "title": "kernel upgrade", "text": "6.8 to 6.11"}); code != 200 {
		t.Fatalf("event by admin: %d %s", code, body)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/events", "", map[string]any{"source": "web-1", "title": "x"}); code != http.StatusForbidden {
		t.Errorf("event by a viewer: %d", code)
	}
	if code, _ := do(t, admin, "POST", h.URL+"/api/v1/events", "", map[string]any{"source": "web-1", "title": ""}); code != http.StatusBadRequest {
		t.Errorf("event without a title: %d", code)
	}
	_, list := do(t, viewer, "GET", h.URL+"/api/v1/events?source=web-1&start=1h", "", nil)
	if !strings.Contains(list, "kernel upgrade") || strings.Contains(list, "deploy 1.4.2") {
		t.Errorf("events for web-1: %s", list)
	}
}
