//go:build darwin && cgo

package collect

import (
	"context"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCompareWithMacTools checks the live readings against iostat, vm_stat, sysctl, netstat and df on
// the Mac running the test, the macOS counterpart of TestCompareWithProcps. It runs only when
// WATCHTOWER_COMPARE=1: there is no CI on a Mac, so it is run by hand before a release with macOS changes.
func TestCompareWithMacTools(t *testing.T) {
	if os.Getenv("WATCHTOWER_COMPARE") != "1" {
		t.Skip("set WATCHTOWER_COMPARE=1 to compare against iostat, vm_stat, sysctl, netstat and df")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(out)
	}
	num := func(s string) float64 {
		t.Helper()
		v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(s), "."), 64)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		return v
	}
	near := func(what string, got, want, tol float64, relative bool) {
		t.Helper()
		diff := math.Abs(got - want)
		if relative {
			diff = diff / math.Max(math.Abs(want), 1)
		}
		t.Logf("%-22s watchtower %16.2f  tool %16.2f", what, got, want)
		if diff > tol {
			t.Errorf("%s: watchtower %.2f, tool %.2f, more than %g apart", what, got, want, tol)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // one busy core, so user time has something to agree on
		for ctx.Err() == nil {
		}
	}()
	time.Sleep(200 * time.Millisecond)

	h := NewHost()
	// iostat's second report covers the second after its first, the same second as the two Fast calls.
	iostat := exec.Command("iostat", "-c", "2", "-w", "1", "-n", "0")
	var ioOut strings.Builder
	iostat.Stdout = &ioOut
	if err := iostat.Start(); err != nil {
		t.Fatal(err)
	}
	first, err := h.Fast()
	if err != nil {
		t.Fatal(err)
	}
	prev := Snapshot{At: time.Now(), Samples: first}
	time.Sleep(time.Second)
	second, err := h.Fast()
	if err != nil {
		t.Fatal(err)
	}
	cur := Snapshot{At: time.Now(), Samples: second}
	if err := iostat.Wait(); err != nil {
		t.Fatal(err)
	}
	cancel()
	idx := cur.index()
	val := func(metric string, labels ...Label) float64 {
		return idx[Sample{Metric: metric, Labels: labels}.Key()].Value
	}

	// host_processor_info's ticks become seconds at _SC_CLK_TCK a second: over one second, every core's
	// seconds together come to the number of cores.
	var cpuSecs float64
	pi := prev.index()
	for _, mode := range []string{"user", "system", "idle", "nice"} {
		k := Sample{Metric: "host.cpu.seconds", Labels: []Label{label("mode", mode)}}.Key()
		cpuSecs += idx[k].Value - pi[k].Value
	}
	ncpu := val("host.cpu.count")
	near("cpu seconds per second", cpuSecs/cur.At.Sub(prev.At).Seconds(), ncpu, 0.05, true)

	lines := strings.Split(strings.TrimSpace(ioOut.String()), "\n")
	last := strings.Fields(lines[len(lines)-1]) // us sy id 1m 5m 15m
	c := CPUBetween(prev, cur)
	near("cpu us", c.User, num(last[0]), 5, false)
	near("cpu sy", c.System, num(last[1]), 5, false)
	near("cpu id", c.Idle, num(last[2]), 5, false)

	// Memory used as Activity Monitor counts it, from vm_stat's own figures.
	vm := run("vm_stat")
	page := num(regexp.MustCompile(`page size of (\d+) bytes`).FindStringSubmatch(vm)[1])
	pages := func(name string) float64 {
		m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `:\s+(\d+)`).FindStringSubmatch(vm)
		if m == nil {
			t.Fatalf("vm_stat has no %q", name)
		}
		return num(m[1])
	}
	used := (pages("Anonymous pages") - pages("Pages purgeable") + pages("Pages wired down") + pages("Pages occupied by compressor")) * page
	near("memory used", val("host.mem.used_bytes"), used, 0.02, true)
	near("memory total", val("host.mem.total_bytes"), num(run("sysctl", "-n", "hw.memsize")), 0, true)

	swap := regexp.MustCompile(`total = ([\d.]+)M\s+used = ([\d.]+)M`).FindStringSubmatch(run("sysctl", "-n", "vm.swapusage"))
	near("swap total", val("host.mem.swap_total_bytes"), num(swap[1])*(1<<20), 0.01, true)
	near("swap used", val("host.mem.swap_used_bytes"), num(swap[2])*(1<<20), 0.02, true)

	load := strings.Fields(strings.Trim(strings.TrimSpace(run("sysctl", "-n", "vm.loadavg")), "{}"))
	near("load 1", val("host.load.1"), num(load[0]), 0.5, false)
	near("load 15", val("host.load.15"), num(load[2]), 0.1, false)

	// en0's byte counters against netstat's Link# line (Name Mtu Network Address Ipkts Ierrs Ibytes Opkts Oerrs Obytes).
	for _, line := range strings.Split(run("netstat", "-ib", "-I", "en0"), "\n") {
		f := strings.Fields(line)
		if len(f) >= 10 && strings.HasPrefix(f[2], "<Link#") {
			en0 := label("iface", "en0")
			near("en0 rx bytes", val("host.net.rx_bytes", en0), num(f[6]), 0.01, true)
			near("en0 tx bytes", val("host.net.tx_bytes", en0), num(f[9]), 0.01, true)
		}
	}

	slow, err := h.Slow()
	if err != nil {
		t.Fatal(err)
	}
	var root, uptime Sample
	var rootAvail Sample
	for _, s := range slow {
		switch {
		case s.Metric == "host.fs.size_bytes" && labelValue(s, "mount") == "/":
			root = s
		case s.Metric == "host.fs.avail_bytes" && labelValue(s, "mount") == "/":
			rootAvail = s
		case s.Metric == "host.uptime_seconds":
			uptime = s
		}
	}
	df := strings.Fields(strings.Split(strings.TrimSpace(run("df", "-k", macDataVolume)), "\n")[1])
	near("/ size", root.Value, num(df[1])*1024, 0.01, true)
	near("/ available", rootAvail.Value, num(df[3])*1024, 0.01, true)

	boot := regexp.MustCompile(`sec = (\d+)`).FindStringSubmatch(run("sysctl", "-n", "kern.boottime"))
	near("uptime", uptime.Value, time.Since(time.Unix(int64(num(boot[1])), 0)).Seconds(), 5, false)
}
