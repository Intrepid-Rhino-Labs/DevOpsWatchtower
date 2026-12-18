package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// A task-mode agent reads its task's metadata endpoint, pushes the task's use under its source, and says
// goodbye when the task stops, so the computer is retired rather than missed.
func TestTaskModeAgentPushesTheTaskAndSaysGoodbye(t *testing.T) {
	var cpuNs atomic.Int64
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/task":
			io.WriteString(w, `{"Cluster":"agents-computers","TaskARN":"arn:aws:ecs:us-east-1:1:task/agents-computers/abc123","Family":"computer","Revision":"3",
"LaunchType":"FARGATE","AvailabilityZone":"us-east-1b","Limits":{"CPU":1,"Memory":2048},"Containers":[{"DockerId":"d1","Name":"computer"}]}`)
		case "/task/stats":
			// Half a CPU's worth of work between reads, whatever their spacing.
			n := cpuNs.Add(int64(10 * time.Millisecond))
			fmt.Fprintf(w, `{"d1":{"cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":700000000,"limit":2147483648,"stats":{"inactive_file":200000000}},"networks":{"eth1":{"rx_bytes":10,"tx_bytes":20}}}}`, n)
		default:
			http.NotFound(w, r)
		}
	}))
	defer meta.Close()

	c := newCollector(t, nil)
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	host := &collect.Host{Root: "../collect/testdata/vm", PageSize: 4096, Now: time.Now,
		Statfs: func(string) (collect.FSStat, error) { return collect.FSStat{}, errors.New("none") }}
	a := &Agent{Host: host, Buffer: buf, Interval: 20 * time.Millisecond, SlowEvery: 10,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sender: &Sender{Buffer: buf, Pusher: c.pusher(t, "computer-42"), Source: "computer-42"},
		Task:   &collect.TaskStats{URI: meta.URL, Labels: []collect.Label{{Name: "computer", Value: "c-42"}}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	series := func(metric string) []store.Series {
		s, _ := c.store.Query(context.Background(), math.MinInt64, math.MaxInt64,
			labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric), labels.MustNewMatcher(labels.MatchEqual, "source", "computer-42"))
		return s
	}
	eventually(t, "task utilization", func() bool { return len(series("task.cpu.utilization")) > 0 })
	info := series("task.info")
	if len(info) != 1 || info[0].Labels.Get("task_id") != "abc123" || info[0].Labels.Get("computer") != "c-42" || info[0].Labels.Get("family") != "computer:3" {
		t.Fatalf("task.info = %v", info)
	}
	if mem := series("task.memory.used_bytes"); len(mem) != 1 || mem[0].Points[len(mem[0].Points)-1].V != 500e6 {
		t.Errorf("memory = %v, want usage less inactive_file", mem)
	}
	if host := series("host.cpu.seconds"); len(host) != 0 {
		t.Errorf("task mode read the host's /proc: %v", host)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("agent did not stop")
	}
	if r := c.h.API.Retired.All()["computer-42"]; r.Reason == "" {
		t.Errorf("no goodbye when the task stopped: %+v", r)
	}
}
