// Package e2e runs the built collector binary.
package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/load"
)

func buildCollector(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "watchtower")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/cmd/watchtower").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

var addrRE = regexp.MustCompile(`addr=(\S+)`)

// testOrigin is the origin the e2e collectors are told they serve; browser-style requests carry it.
const testOrigin = "http://watchtower.test"

// signIn uses an invite link from `watchtower admin` and returns a client holding the session.
func signIn(t *testing.T, bin, dataDir, base string) *http.Client {
	t.Helper()
	link := adminCmd(t, bin, dataDir, "--origin", testOrigin, "invite", "e2e@example.com", "viewer")
	token := strings.SplitN(link, "token=", 2)[1]
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", base+"/auth/link", strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", testOrigin)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign in with the invite link: %s", res.Status)
	}
	return c
}

// adminCmd runs `watchtower admin` on the data directory and returns what it prints.
func adminCmd(t *testing.T, bin, dataDir string, args ...string) string {
	t.Helper()
	out, err := exec.Command(bin, append([]string{"admin", "--data", dataDir}, args...)...).Output()
	if err != nil {
		t.Fatalf("watchtower admin %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// logLine is one line of a collector's stderr, stamped when the test read it.
type logLine struct {
	at   time.Time
	text string
}

// collectorLog keeps every stderr line of one collector start.
type collectorLog struct {
	mu      sync.Mutex
	lines   []logLine
	done    chan struct{}
	changed chan struct{} // gets a value when a line is added, for waitFor
}

func (l *collectorLog) add(text string) {
	l.mu.Lock()
	l.lines = append(l.lines, logLine{time.Now(), text})
	l.mu.Unlock()
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// waitFor returns when the first line read at or after since that matches re was read, waiting up to
// timeout for it. It reports false when no such line came.
func (l *collectorLog) waitFor(re *regexp.Regexp, since time.Time, timeout time.Duration) (time.Time, bool) {
	deadline := time.After(timeout)
	for {
		l.mu.Lock()
		for _, ln := range l.lines {
			if !ln.at.Before(since) && re.MatchString(ln.text) {
				l.mu.Unlock()
				return ln.at, true
			}
		}
		l.mu.Unlock()
		select {
		case <-l.changed:
		case <-l.done:
			return time.Time{}, false
		case <-deadline:
			return time.Time{}, false
		}
	}
}

// matching returns the lines that match re, after the reader has seen the end of stderr.
func (l *collectorLog) matching(re *regexp.Regexp) []logLine {
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logLine
	for _, ln := range l.lines {
		if re.MatchString(ln.text) {
			out = append(out, ln)
		}
	}
	return out
}

// startCollectorLogged is startCollector keeping the collector's stderr: every line in memory, and in
// logPath too when it is set.
func startCollectorLogged(t *testing.T, bin, dataDir, logPath string) (*exec.Cmd, string, *collectorLog) {
	t.Helper()
	cmd := exec.Command(bin, "--listen", "127.0.0.1:0", "--data", dataDir, "--origin", testOrigin)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	var file io.Writer = io.Discard
	if logPath != "" {
		f, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		file = f
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	log := &collectorLog{done: make(chan struct{}), changed: make(chan struct{}, 1)}
	addr := make(chan string, 1)
	go func() {
		defer close(log.done)
		defer close(addr)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			log.add(sc.Text())
			fmt.Fprintln(file, sc.Text())
			if m := addrRE.FindStringSubmatch(sc.Text()); m != nil {
				select {
				case addr <- m[1]:
				default:
				}
			}
		}
	}()
	if a, ok := <-addr; ok {
		return cmd, "http://" + a, log
	}
	cmd.Process.Kill()
	cmd.Wait()
	t.Fatalf("collector exited before listening")
	return nil, "", nil
}

type querySeries struct {
	Labels map[string]string `json:"labels"`
	Points [][2]float64      `json:"points"`
}

// loss is what a check found missing for one source: ticks are counted per series, so a tick missing
// from 3 series counts 3.
type loss struct {
	missing   int // series ticks with no sample
	wrong     int // series ticks with a sample at the wrong time or with the wrong value
	firstTick int // the lowest tick that is missing or wrong
	lastTick  int
	series    int // series with at least one missing or wrong tick
}

func (l loss) none() bool { return l.missing == 0 && l.wrong == 0 }

// ackedLoss reads every tick up to acked back from the collector and counts the series ticks that do
// not hold exactly the sample load wrote.
func ackedLoss(t *testing.T, viewerClient *http.Client, url string, cfg load.Config, source string, acked uint64) loss {
	t.Helper()
	const window = 900
	l := loss{firstTick: -1, lastTick: -1}
	bad := map[string]bool{}
	mark := func(series string, tick int) {
		bad[series] = true
		if l.firstTick < 0 || tick < l.firstTick {
			l.firstTick = tick
		}
		l.lastTick = max(l.lastTick, tick)
	}
	for from := 0; from < int(acked); from += window {
		to := min(from+window, int(acked)) - 1
		start := cfg.Start.Add(time.Duration(from) * time.Second).UnixMilli()
		end := cfg.Start.Add(time.Duration(to) * time.Second).UnixMilli()
		q := fmt.Sprintf("%s/api/v1/query?metric=%s&source=%s&start=%.3f&end=%.3f&max_points=1000",
			url, load.Metric, source, float64(start)/1000, float64(end)/1000)
		res, err := viewerClient.Get(q)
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
		got := map[string]querySeries{}
		for _, s := range body.Series {
			got[s.Labels["series"]] = s
		}
		for idx := range cfg.SeriesPerSource {
			name := fmt.Sprintf("s%04d", idx)
			byTick := map[int]float64{}
			for _, p := range got[name].Points {
				ms := int64(p[0]) - cfg.Start.UnixMilli()
				tick := int(ms / 1000)
				if ms%1000 != 0 || tick < from || tick > to {
					l.wrong++
					mark(name, from)
					continue
				}
				byTick[tick] = p[1]
			}
			for tick := from; tick <= to; tick++ {
				v, ok := byTick[tick]
				switch {
				case !ok:
					l.missing++
					mark(name, tick)
				case v != load.Value(idx, tick):
					l.wrong++
					mark(name, tick)
				}
			}
		}
	}
	l.series = len(bad)
	return l
}

// TestKillDuringIngestLosesNothingAcked kills the collector with SIGKILL while sources push, restarts it
// on the same data, and checks that every acked batch is stored. It repeats over several rounds so that
// later rounds also check data recovered by earlier restarts. The ticks run from 30 minutes back to at
// most 10 minutes ahead (store.MaxFuture), so every sample takes the TSDB's in-order path.
func TestKillDuringIngestLosesNothingAcked(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and kills the collector binary")
	}
	killRounds(t, time.Now().Add(-30*time.Minute).Truncate(time.Second), 2400, nil)
}

// TestKillDuringOutOfOrderIngest is the same with samples six hours old, as an agent replaying a long
// outage sends: the TSDB takes them through its out-of-order head and write-behind log. It loses a few
// acked samples in about a third of runs, so it runs only with WATCHTOWER_OOO_KILL=1 until that is fixed.
func TestKillDuringOutOfOrderIngest(t *testing.T) {
	if os.Getenv("WATCHTOWER_OOO_KILL") != "1" {
		t.Skip("known to lose acked out-of-order samples; set WATCHTOWER_OOO_KILL=1")
	}
	killRounds(t, time.Now().Add(-6*time.Hour).Truncate(time.Second), 0, nil)
}

// oooCompactionStarted is the TSDB's log line once out-of-order compaction has m-mapped every series'
// out-of-order head chunk and starts writing its blocks. From the m-map until the blocks are written,
// those chunks sit in the head chunk writer's buffer, which nothing flushes during the compaction, while
// appends go on.
var oooCompactionStarted = regexp.MustCompile(`out-of-order compaction started`)

// TestKillAtOutOfOrderCompaction is the out-of-order kill test with each round's kill timed from the
// out-of-order compaction's start, so every run kills inside one: 25 ms after the "started" line, once
// more pushes have reached series whose head chunks were m-mapped. A round with no out-of-order
// compaction within 3 seconds is killed then. It runs only with WATCHTOWER_OOO_KILL=1.
func TestKillAtOutOfOrderCompaction(t *testing.T) {
	if os.Getenv("WATCHTOWER_OOO_KILL") != "1" {
		t.Skip("kills inside out-of-order compactions; set WATCHTOWER_OOO_KILL=1")
	}
	killRounds(t, time.Now().Add(-6*time.Hour).Truncate(time.Second), 0,
		&killTrigger{re: oooCompactionStarted, after: 25 * time.Millisecond})
}

// TestKillAtOutOfOrderCompactionStart kills as soon as the test reads the "started" line, at the start
// of the window in which the m-mapped chunks are only in the chunk writer's buffer. It runs only with
// WATCHTOWER_OOO_KILL=1.
func TestKillAtOutOfOrderCompactionStart(t *testing.T) {
	if os.Getenv("WATCHTOWER_OOO_KILL") != "1" {
		t.Skip("kills inside out-of-order compactions; set WATCHTOWER_OOO_KILL=1")
	}
	killRounds(t, time.Now().Add(-6*time.Hour).Truncate(time.Second), 0,
		&killTrigger{re: oooCompactionStarted, after: 0})
}

// TestKillDuringOutOfOrderIngestNoCompaction is the out-of-order kill test with ticks 2.5 hours old.
// Every round's ticks stay more than an hour behind the seq samples at now, so they take the out-of-order
// path, but the in-order head spans 2.5 hours, under the 3 hours that make it compactable, so neither
// head is ever compacted. It is a diagnostic for the six-hour loss and runs only with
// WATCHTOWER_OOO_KILL=1.
func TestKillDuringOutOfOrderIngestNoCompaction(t *testing.T) {
	if os.Getenv("WATCHTOWER_OOO_KILL") != "1" {
		t.Skip("diagnostic for the out-of-order kill loss; set WATCHTOWER_OOO_KILL=1")
	}
	killRounds(t, time.Now().Add(-150*time.Minute).Truncate(time.Second), 0, nil)
}

// eventRE picks the collector log lines a kill is timed against: compactions of either head, head GC,
// WAL checkpoints, and every warning and error.
var eventRE = regexp.MustCompile(`compaction|write block|Head GC|WAL checkpoint|level=WARN|level=ERROR`)

// killTrigger times a round's kill from a collector log line: after the first line at or after the
// round's start that matches re. A round with no such line within triggerWait is killed then.
type killTrigger struct {
	re    *regexp.Regexp
	after time.Duration
}

const triggerWait = 3 * time.Second

// killRounds runs 5 rounds of load on one data dir, each killed with SIGKILL, then starts the collector
// once more. After every restart it reads back every earlier round's acked ticks, so a loss is pinned to
// the restart that first shows it. It keeps each start's stderr (in WATCHTOWER_KILL_LOGS when set) and
// logs one line per round and per check that a script can collect across runs, all starting "KILLRUN".
func killRounds(t *testing.T, start time.Time, ticks int, trig *killTrigger) {
	bin := buildCollector(t)
	dataDir := t.TempDir()
	logDir := os.Getenv("WATCHTOWER_KILL_LOGS")
	if logDir != "" {
		logDir = filepath.Join(logDir, fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano()))
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath := func(n int) string {
		if logDir == "" {
			return ""
		}
		return filepath.Join(logDir, fmt.Sprintf("start%d.log", n))
	}
	r := rand.New(rand.NewPCG(7, 11))
	groupKey := adminCmd(t, bin, dataDir, "group-key", "load")
	run := fmt.Sprintf("%s/%d", t.Name(), time.Now().UnixNano())

	type round struct {
		cfg   load.Config
		acked map[string]uint64
	}
	var rounds []round
	lost := false
	triggered := 0
	// check reads back every earlier round after start n, and logs each source with anything missing.
	check := func(n int, url string) {
		viewer := signIn(t, bin, dataDir, url)
		for rn, rd := range rounds {
			sources := make([]string, 0, len(rd.acked))
			for s := range rd.acked {
				sources = append(sources, s)
			}
			slices.Sort(sources)
			for _, source := range sources {
				l := ackedLoss(t, viewer, url, rd.cfg, source, rd.acked[source])
				if l.none() {
					continue
				}
				lost = true
				t.Logf("KILLRUN %s check after_start=%d round=%d source=%s acked=%d missing=%d wrong=%d series=%d ticks=%d..%d",
					run, n, rn, source, rd.acked[source], l.missing, l.wrong, l.series, l.firstTick, l.lastTick)
			}
		}
		t.Logf("KILLRUN %s checked after_start=%d rounds=%d", run, n, len(rounds))
	}
	for n := range 5 {
		cmd, url, log := startCollectorLogged(t, bin, dataDir, logPath(n))
		if n > 0 {
			check(n, url)
		}
		cfg := load.Config{
			URL: url, Prefix: fmt.Sprintf("r%d-", n), Sources: 8, SeriesPerSource: 50,
			Start: start, BatchesPerPush: 5, StopOnError: true, GroupKey: groupKey, Ticks: ticks,
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan load.Result, 1)
		loadStart := time.Now()
		go func() { done <- load.Run(ctx, cfg) }()
		delay := time.Duration(300+r.IntN(1200)) * time.Millisecond
		killedBy := "delay"
		if trig == nil {
			time.Sleep(delay)
		} else if at, ok := log.waitFor(trig.re, loadStart, triggerWait); ok {
			time.Sleep(time.Until(at.Add(trig.after)))
			killedBy = "line"
			triggered++
		} else {
			killedBy = "timeout"
		}
		killAt := time.Now()
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-log.done // read all of stderr before Wait closes the pipe
		cmd.Wait()
		res := <-done
		cancel()
		var total uint64
		for _, a := range res.Acked {
			total += a
		}
		t.Logf("KILLRUN %s round=%d kill_ms=%d killed_by=%s acked_batches=%d samples=%d rejected=%d failed_pushes=%d",
			run, n, killAt.Sub(loadStart).Milliseconds(), killedBy, total, res.Samples, res.Rejected, res.Failures)
		for _, ev := range log.matching(eventRE) {
			t.Logf("KILLRUN %s round=%d event_ms=%d before_kill_ms=%d line=%q", run, n,
				ev.at.Sub(loadStart).Milliseconds(), killAt.Sub(ev.at).Milliseconds(), ev.text)
		}
		if res.Rejected != 0 {
			t.Errorf("round %d: the collector acked pushes with %d rejected samples", n, res.Rejected)
		}
		if total == 0 {
			t.Fatalf("round %d acked nothing before the kill", n)
		}
		rounds = append(rounds, round{cfg, res.Acked})
	}

	cmd, url, _ := startCollectorLogged(t, bin, dataDir, logPath(5))
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	check(5, url)
	if lost {
		t.Errorf("acked samples are missing; see the KILLRUN check lines")
	}
	if trig != nil && triggered == 0 {
		t.Errorf("no round was killed from a %q line", trig.re)
	}
}
