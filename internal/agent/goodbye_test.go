package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
)

// runningAgent starts an agent that reads the recorded VM fixtures every 20 ms and pushes as host-a.
func runningAgent(t *testing.T, c *collector, spot *Spot) (stop func()) {
	t.Helper()
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	host := &collect.Host{Root: "../collect/testdata/vm", PageSize: 4096, Now: time.Now,
		Statfs: func(string) (collect.FSStat, error) {
			return collect.FSStat{}, errors.New("no filesystems in the fixture")
		}}
	a := &Agent{Host: host, Buffer: buf, Interval: 20 * time.Millisecond, SlowEvery: 10, Spot: spot,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sender: &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("agent did not stop")
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *collector) arrivedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.arrived)
}

func TestAgentSaysGoodbyeWhenStopped(t *testing.T) {
	c := newCollector(t, nil)
	stop := runningAgent(t, c, nil)
	eventually(t, "a push", func() bool { return c.arrivedCount() > 2 })
	if _, retired := c.h.API.Retired.All()["host-a"]; retired {
		t.Fatal("retired while running")
	}
	stop() // what SIGTERM does: the agent's context ends
	if r, ok := c.h.API.Retired.All()["host-a"]; !ok || r.Reason != "shutdown" {
		t.Errorf("after stop: %+v, %v; want retired for shutdown", r, ok)
	}
}

func TestSpotNoticeSaysGoodbyeAndKeepsReporting(t *testing.T) {
	var notice atomic.Bool
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" && r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") != "":
			io.WriteString(w, "tok")
		case r.Header.Get("X-aws-ec2-metadata-token") != "tok":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/spot/instance-action" && notice.Load():
			io.WriteString(w, `{"action": "terminate", "time": "2026-11-14T12:02:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer imds.Close()
	c := newCollector(t, nil)
	stop := runningAgent(t, c, &Spot{URL: imds.URL, Every: 20 * time.Millisecond})
	eventually(t, "a push", func() bool { return c.arrivedCount() > 2 })
	time.Sleep(100 * time.Millisecond) // several polls with no notice
	if _, retired := c.h.API.Retired.All()["host-a"]; retired {
		t.Fatal("retired with no notice")
	}
	notice.Store(true)
	eventually(t, "the spot goodbye", func() bool { return c.h.API.Retired.All()["host-a"].Reason == "spot-interruption" })
	// It keeps reporting, and stays retired while it does.
	n := c.arrivedCount()
	eventually(t, "more pushes", func() bool { return c.arrivedCount() > n+3 })
	if r := c.h.API.Retired.All()["host-a"]; r.Reason != "spot-interruption" {
		t.Errorf("while reporting after the notice: %+v", r)
	}
	stop()
	if r := c.h.API.Retired.All()["host-a"]; r.Reason != "spot-interruption" {
		t.Errorf("after stop: %+v, want the spot reason kept", r)
	}
}

func TestSpotWatchEndsOffEC2(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	done := make(chan struct{})
	go func() {
		(&Spot{URL: gone.URL, Every: time.Millisecond}).Watch(context.Background(), func() { t.Error("notice off EC2") })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch kept polling with no metadata service")
	}
}

// sleepingAgent is runningAgent with the agent itself, to call Sleep and Wake on as macOS would.
func sleepingAgent(t *testing.T, c *collector) (*Agent, func()) {
	t.Helper()
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	host := &collect.Host{Root: "../collect/testdata/vm", PageSize: 4096, Now: time.Now,
		Statfs: func(string) (collect.FSStat, error) { return collect.FSStat{}, errors.New("none") }}
	a := &Agent{Host: host, Buffer: buf, Interval: 20 * time.Millisecond, SlowEvery: 10,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sender: &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	return a, func() { cancel(); <-done }
}

func TestSleepSaysGoodbyeAndWakeComesBack(t *testing.T) {
	c := newCollector(t, nil)
	a, stop := sleepingAgent(t, c)
	defer stop()
	eventually(t, "a push", func() bool { return c.arrivedCount() > 2 })
	a.Sleep(context.Background())
	if r := c.h.API.Retired.All()["host-a"]; r.Reason != "sleep" {
		t.Fatalf("after sleep: %+v, want retired for sleep", r)
	}
	// Pushes that slip out before the Mac sleeps keep it asleep.
	n := c.arrivedCount()
	eventually(t, "a push after the goodbye", func() bool { return c.arrivedCount() > n+1 })
	if r := c.h.API.Retired.All()["host-a"]; r.Reason != "sleep" {
		t.Errorf("a push after the goodbye woke it: %+v", r)
	}
	a.Wake()
	eventually(t, "back after wake", func() bool { _, retired := c.h.API.Retired.All()["host-a"]; return !retired })
}

func TestSleepOnAnOldCollectorSaysShutdownAndLosesNothing(t *testing.T) {
	c := newCollector(t, nil)
	c.old.Store(true)
	a, stop := sleepingAgent(t, c)
	defer stop()
	eventually(t, "a push", func() bool { return c.arrivedCount() > 2 })
	a.Sleep(context.Background())
	if r := c.h.API.Retired.All()["host-a"]; r.Reason != "shutdown" {
		t.Fatalf("after sleep on an old collector: %+v, want retired for shutdown", r)
	}
	if n := a.Sender.Rejected.Load(); n != 0 {
		t.Errorf("%d batches refused with the sleep goodbye and dropped", n)
	}
	a.Wake()
	eventually(t, "back after wake", func() bool { _, retired := c.h.API.Retired.All()["host-a"]; return !retired })
}

func TestBatteryIntervalFollowsTheBattery(t *testing.T) {
	a := &Agent{Interval: 10 * time.Second, BatteryInterval: 20 * time.Second}
	if a.interval() != 10*time.Second {
		t.Errorf("on power: %v", a.interval())
	}
	a.onBattery.Store(true)
	if a.interval() != 20*time.Second {
		t.Errorf("on battery: %v", a.interval())
	}
	a.BatteryInterval = 0
	if a.interval() != 10*time.Second {
		t.Errorf("no battery interval set: %v", a.interval())
	}
}

func TestAgentStopsPastMaxRSSWithoutGoodbye(t *testing.T) {
	c := newCollector(t, nil)
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	// A root holding only the agent's own resident size: 300 MB, past the 256 MB limit.
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "proc/self"), 0o755)
	os.WriteFile(filepath.Join(root, "proc/self/statm"), []byte("100000 76800 0 0 0 0 0\n"), 0o644)
	host := &collect.Host{Root: root, PageSize: 4096, Now: time.Now,
		Statfs: func(string) (collect.FSStat, error) { return collect.FSStat{}, errors.New("none") }}
	a := &Agent{Host: host, Buffer: buf, Interval: 20 * time.Millisecond, SlowEvery: 10, MaxRSS: 256 << 20,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sender: &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"}}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrOverMemory) {
			t.Fatalf("run = %v, want ErrOverMemory", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent kept running past MaxRSS")
	}
	if _, retired := c.h.API.Retired.All()["host-a"]; retired {
		t.Error("a memory restart said goodbye")
	}
}
