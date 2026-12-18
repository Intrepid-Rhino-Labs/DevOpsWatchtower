package probe

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestStoppedServiceFiresItsProbeRule(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := &clock{time.Now().Truncate(time.Second)}
	so := store.DefaultOptions()
	so.Logger, so.Now = quiet, c.now
	st, err := store.Open(filepath.Join(t.TempDir(), "tsdb"), so)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer smtp.Close()

	var broken atomic.Bool
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok")
	}))
	rules, err := alarm.ParseRules([]byte(`
notify: [ops@example.com]
rules:
  - {name: api-down, kind: probe, probe: api, failures: 3}
probes:
  http:
    - {name: api, url: "` + svc.URL + `/healthz", every: 30s, timeout: 2s}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Store: st, Rules: rules, Client: &http.Client{Timeout: 2 * time.Second}, Now: c.now, Logger: quiet}
	e := &alarm.Engine{DB: db, Store: st, Rules: rules, Mail: mail.SMTP{Addr: smtp.Addr(), From: "wt@localhost"}, Now: c.now, Logger: quiet}
	if err := e.Init(); err != nil {
		t.Fatal(err)
	}
	tick := func() {
		c.t = c.t.Add(30 * time.Second)
		r.HTTP(context.Background(), rules.Probes.HTTP[0])
		if err := e.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		alarms, _ := e.Current()
		for _, a := range alarms {
			return a.State
		}
		return alarm.StateOK
	}
	for range 3 {
		tick()
	}
	if s := state(); s != alarm.StateOK {
		t.Fatalf("healthy service: %s", s)
	}
	broken.Store(true)
	tick()
	tick()
	if s := state(); s != alarm.StateOK {
		t.Fatalf("two failures: %s", s)
	}
	tick()
	if s := state(); s != alarm.StateFiring {
		t.Fatalf("three failures: %s", s)
	}
	broken.Store(false)
	tick()
	if s := state(); s != alarm.StateOK {
		t.Fatalf("after recovery: %s", s)
	}
	// Now the service stops altogether: connection refused rather than a 503.
	svc.Close()
	for range 3 {
		tick()
	}
	if s := state(); s != alarm.StateFiring {
		t.Fatalf("stopped service: %s", s)
	}
	var subjects []string
	for _, m := range smtp.Messages() {
		for _, line := range strings.Split(m.Data, "\n") {
			if s, ok := strings.CutPrefix(line, "Subject: "); ok {
				subjects = append(subjects, strings.TrimSpace(s))
			}
		}
	}
	want := []string{"[DevOpsWatchtower] watchtower/api: 1 firing", "[DevOpsWatchtower] watchtower/api: 1 resolved", "[DevOpsWatchtower] watchtower/api: 1 firing"}
	if strings.Join(subjects, "|") != strings.Join(want, "|") {
		t.Errorf("emails = %q, want %q", subjects, want)
	}
	series, _ := st.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "probe.status"), labels.MustNewMatcher(labels.MatchEqual, "probe", "api"))
	if len(series) != 1 || len(series[0].Points) != 10 || series[0].Points[0].V != 200 || series[0].Points[3].V != 503 || series[0].Points[9].V != 0 {
		t.Errorf("probe.status = %+v", series)
	}
}

// TestSQLProbeAgainstPostgres runs with WATCHTOWER_PG_DSN pointing at a Postgres it may read.
func TestSQLProbeAgainstPostgres(t *testing.T) {
	if os.Getenv("WATCHTOWER_PG_DSN") == "" {
		t.Skip("set WATCHTOWER_PG_DSN to probe a Postgres")
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	so := store.DefaultOptions()
	so.Logger = quiet
	st, err := store.Open(filepath.Join(t.TempDir(), "tsdb"), so)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := &Runner{Store: st, Rules: &alarm.Rules{}, Logger: quiet}
	p := alarm.SQLProbe{Name: "db", DSNEnv: "WATCHTOWER_PG_DSN"}
	if err := r.SQL(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	get := func(metric string) []store.Series {
		s, _ := st.Query(context.Background(), math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric))
		return s
	}
	for _, m := range []string{"pg.connections", "pg.database_bytes", "probe.up"} {
		s := get(m)
		if len(s) != 1 || s[0].Points[0].V <= 0 {
			t.Errorf("%s = %+v", m, s)
		} else {
			t.Logf("%s = %v", m, s[0].Points[0].V)
		}
	}
	for _, s := range get("pg.slot_lag_bytes") {
		t.Logf("slot %s lag %v", s.Labels.Get("slot"), s.Points[0].V)
	}
	if os.Getenv("WATCHTOWER_PG_DOWN_DSN") != "" {
		down := alarm.SQLProbe{Name: "down", DSNEnv: "WATCHTOWER_PG_DOWN_DSN"}
		if err := r.SQL(context.Background(), down); err == nil {
			t.Error("probe of a stopped Postgres succeeded")
		}
		for _, s := range get("probe.up") {
			if s.Labels.Get("probe") == "down" && s.Points[0].V != 0 {
				t.Errorf("probe.up for the stopped Postgres = %v", s.Points[0].V)
			}
		}
	}
}
