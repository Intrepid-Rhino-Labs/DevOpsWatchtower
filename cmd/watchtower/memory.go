package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// memoryLimit sets the Go runtime's soft memory limit, unless GOMEMLIMIT already did: 90% of the
// service's cgroup limit (MemoryHigh, else MemoryMax), else 75% of the machine's memory. Near the limit
// the collector collects garbage harder instead of growing into the kernel's OOM killer. It returns the
// limit and where it came from, or 0 when it set none.
func memoryLimit(root string) (int64, string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return debug.SetMemoryLimit(-1), "GOMEMLIMIT"
	}
	for _, f := range []string{"memory.high", "memory.max"} {
		if n, ok := cgroupBytes(root, f); ok {
			limit := n / 10 * 9
			debug.SetMemoryLimit(limit)
			return limit, "cgroup " + f
		}
	}
	if total, ok := memTotal(root); ok {
		limit := total / 4 * 3
		debug.SetMemoryLimit(limit)
		return limit, "machine memory"
	}
	return 0, ""
}

// cgroupBytes reads a cgroup v2 memory file of this process's cgroup, under root ("/" on a live host).
func cgroupBytes(root, file string) (int64, bool) {
	data, err := os.ReadFile(root + "proc/self/cgroup")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		// cgroup v2 has one line, "0::/system.slice/watchtower.service".
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			v, err := os.ReadFile(root + "sys/fs/cgroup" + path + "/" + file)
			if err != nil {
				return 0, false
			}
			n, err := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
			return n, err == nil && n > 0 // "max" (no limit) fails to parse
		}
	}
	return 0, false
}

func memTotal(root string) (int64, bool) {
	f, err := os.Open(root + "proc/meminfo")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			return kb << 10, err == nil
		}
	}
	return 0, false
}

// debugServer serves Go's profiles (/debug/pprof/) on addr, which must be on the loopback interface:
// profiles show what the process holds, so they are for someone on the machine (or over SSM), never the
// network.
func debugServer(ctx context.Context, addr string, logger *slog.Logger) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--debug-listen: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("--debug-listen must be a loopback address, such as 127.0.0.1:6060")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// Something else has the port: the collector runs without profiles rather than not at all.
		logger.Warn("debug listener", "addr", addr, "err", err)
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	go srv.Serve(ln)
	logger.Info("profiles", "url", "http://"+ln.Addr().String()+"/debug/pprof/")
	return nil
}

// reportMemory logs the collector's memory and what holds it every interval, so the journal shows what
// grew before a restart or an OOM kill. extra adds the collector's own counts (series in memory, sources
// in the live hubs, pushes in progress).
func reportMemory(ctx context.Context, logger *slog.Logger, every time.Duration, extra func() []any) {
	t := time.NewTicker(every)
	defer t.Stop()
	peak := newHeapPeak()
	sample := time.NewTicker(heapSampleEvery)
	defer sample.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-sample.C:
			peak.sample(now)
			continue
		case <-t.C:
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		top, at := peak.take()
		args := []any{"heap_mb", m.HeapAlloc >> 20, "heap_inuse_mb", m.HeapInuse >> 20, "sys_mb", m.Sys >> 20,
			"peak_heap_mb", top >> 20, "peak_at", at.UTC().Format(time.TimeOnly),
			"goroutines", runtime.NumGoroutine(), "gc", m.NumGC}
		logger.Info("memory", append(args, extra()...)...)
	}
}

// heapSampleEvery is how often the heap is read between memory lines, to catch a short peak: the Go
// runtime keeps the memory a peak took, so the peak, not the average, decides how much a collector needs.
const heapSampleEvery = time.Second

// heapPeak keeps the largest heap seen since the last memory line, read through runtime/metrics, which
// does not stop the world as ReadMemStats does.
type heapPeak struct {
	s   []metrics.Sample
	top uint64
	at  time.Time
}

func newHeapPeak() *heapPeak {
	return &heapPeak{s: []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}}
}

func (p *heapPeak) sample(now time.Time) {
	metrics.Read(p.s)
	if p.s[0].Value.Kind() != metrics.KindUint64 {
		return
	}
	if v := p.s[0].Value.Uint64(); v > p.top {
		p.top, p.at = v, now
	}
}

// take returns the peak since the last take, and starts the next one at the heap as it is now.
func (p *heapPeak) take() (uint64, time.Time) {
	p.sample(time.Now())
	top, at := p.top, p.at
	p.top = 0
	p.sample(time.Now())
	return top, at
}
