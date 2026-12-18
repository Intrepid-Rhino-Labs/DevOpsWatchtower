//go:build linux

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAgentRidesOutCollectorKill runs the real agent against the real collector, kills the collector
// with SIGKILL, keeps it down while the agent buffers, restarts it on the same port and data, and checks
// that every batch the agent numbered is stored exactly once. The agent collects every 100 ms, so 60
// seconds down stands for 10 minutes of one-second batches.
func TestAgentRidesOutCollectorKill(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs both binaries")
	}
	down := 60 * time.Second
	if v := os.Getenv("WATCHTOWER_OUTAGE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatal(err)
		}
		down = d
	}
	interval := 100 * time.Millisecond
	if v := os.Getenv("WATCHTOWER_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatal(err)
		}
		interval = d
	}
	collectorBin := buildCollector(t)
	agentBin := filepath.Join(t.TempDir(), "watchtower-agent")
	if out, err := exec.Command("go", "build", "-o", agentBin, "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/cmd/watchtower-agent").CombinedOutput(); err != nil {
		t.Fatalf("go build agent: %v\n%s", err, out)
	}
	dataDir, bufferDir := t.TempDir(), t.TempDir()

	collector, base := startCollector(t, collectorBin, dataDir)
	addr := strings.TrimPrefix(base, "http://")
	tokenFile := filepath.Join(t.TempDir(), "token")
	code := adminCmd(t, collectorBin, dataDir, "enrollment-code", "e2e")
	if out, err := exec.Command(agentBin, "enroll", "--collector", base, "--code", code, "--source", "outage-host", "--token-file", tokenFile).CombinedOutput(); err != nil {
		t.Fatalf("enroll: %v\n%s", err, out)
	}
	agent := exec.Command(agentBin, "--collector", base, "--source", "outage-host", "--buffer-dir", bufferDir, "--interval", interval.String(), "--token-file", tokenFile)
	agentLog, _ := os.Create(filepath.Join(t.TempDir(), "agent.log"))
	agent.Stderr = agentLog
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	defer agent.Process.Kill()

	time.Sleep(10 * time.Second)
	collector.Process.Kill()
	collector.Wait()
	t.Logf("collector killed; down for %v", down)
	time.Sleep(down)

	collector = exec.Command(collectorBin, "--listen", addr, "--data", dataDir, "--origin", testOrigin)
	if err := collector.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { collector.Process.Kill(); collector.Wait() }()
	restarted := time.Now()

	// The agent's backoff reaches 10 s during a long outage, so allow a full step, then replay at 50
	// batches a second, before stopping it with SIGTERM.
	time.Sleep(10*time.Second + 10*time.Second + time.Duration(float64(down)/float64(interval)/50)*time.Second)
	agent.Process.Signal(syscall.SIGTERM)
	if err := agent.Wait(); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
	t.Logf("agent stopped %v after the restart", time.Since(restarted).Round(time.Second))

	logData, _ := os.ReadFile(agentLog.Name())
	var lastSeq, pending uint64
	for _, line := range strings.Split(string(logData), "\n") {
		if strings.Contains(line, `msg=stopped`) {
			for _, f := range strings.Fields(line) {
				fmt.Sscanf(f, "last_seq=%d", &lastSeq)
				fmt.Sscanf(f, "pending=%d", &pending)
			}
		}
	}
	t.Logf("agent numbered %d batches and had %d pending at exit", lastSeq, pending)
	if lastSeq == 0 || pending != 0 {
		t.Fatalf("agent did not catch up before it stopped; its log:\n%s", logData)
	}
	viewer := signIn(t, collectorBin, dataDir, base)
	acked := ackedSeq(t, viewer, base, "outage-host")
	pts := allPoints(t, viewer, base, "outage-host", "watchtower.agent.buffer_bytes")
	dropped := allPoints(t, viewer, base, "outage-host", "watchtower.agent.dropped_batches")
	t.Logf("collector acked seq %d; stored %d batches; agent dropped %v", acked, len(pts), dropped[len(dropped)-1][1])
	if acked != lastSeq || uint64(len(pts)) != lastSeq {
		t.Fatalf("collector acked %d and stored %d batches; the agent numbered %d", acked, len(pts), lastSeq)
	}
	var biggestGap float64
	for i := 1; i < len(pts); i++ {
		gap := pts[i][0] - pts[i-1][0]
		if gap <= 0 {
			t.Fatalf("timestamps not ascending at %d", i)
		}
		biggestGap = max(biggestGap, gap)
	}
	t.Logf("largest gap between stored batches: %.0f ms (interval %v)", biggestGap, interval)
	// The counts above show nothing was lost. A gap means ticks were skipped, so samples were never taken:
	// collection must keep its pace while the buffer writes and syncs, even to a slow disk.
	if biggestGap > 3*float64(interval.Milliseconds()) {
		t.Errorf("a gap of %.0f ms means the agent skipped ticks", biggestGap)
	}
	t.Logf("agent log:\n%s", logData)
}

func ackedSeq(t *testing.T, c *http.Client, base, source string) uint64 {
	t.Helper()
	res, err := c.Get(base + "/api/v1/sources")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Sources []struct {
			Name     string `json:"name"`
			AckedSeq uint64 `json:"acked_seq"`
		} `json:"sources"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	for _, s := range body.Sources {
		if s.Name == source {
			return s.AckedSeq
		}
	}
	t.Fatalf("collector has no source %s", source)
	return 0
}

// allPoints reads one series in windows small enough that the query never thins it.
func allPoints(t *testing.T, c *http.Client, base, source, metric string) [][2]float64 {
	t.Helper()
	var out [][2]float64
	end := time.Now().Add(time.Minute)
	for start := end.Add(-2 * time.Hour); start.Before(end); start = start.Add(50 * time.Second) {
		q := url.Values{
			"metric": {metric}, "source": {source}, "max_points": {"1000"},
			"start": {fmt.Sprintf("%.3f", float64(start.UnixMilli())/1000)},
			"end":   {fmt.Sprintf("%.3f", float64(start.Add(50*time.Second).UnixMilli()-1)/1000)},
		}
		res, err := c.Get(base + "/api/v1/query?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Series []querySeries `json:"series"`
		}
		err = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range body.Series {
			out = append(out, s.Points...)
		}
	}
	return out
}

// startCollector runs the binary on a free port and returns its process and base URL.
func startCollector(t *testing.T, bin, dataDir string) (*exec.Cmd, string) {
	t.Helper()
	cmd, base, _ := startCollectorLogged(t, bin, dataDir, "")
	return cmd, base
}
