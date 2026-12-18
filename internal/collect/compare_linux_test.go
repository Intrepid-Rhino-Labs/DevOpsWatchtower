//go:build linux

package collect

import (
	"context"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCompareWithProcps checks the live readings against vmstat, free and df on the machine running the
// test. It needs procps and coreutils, so it runs only when WATCHTOWER_COMPARE=1.
func TestCompareWithProcps(t *testing.T) {
	if os.Getenv("WATCHTOWER_COMPARE") != "1" {
		t.Skip("set WATCHTOWER_COMPARE=1 to compare against vmstat, free and df")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// One busy core gives the user column something to agree on.
	go func() {
		for ctx.Err() == nil {
		}
	}()
	time.Sleep(200 * time.Millisecond)

	h := NewHost()
	vmstat := exec.Command("vmstat", "1", "2")
	var vmOut strings.Builder
	vmstat.Stdout = &vmOut
	if err := vmstat.Start(); err != nil {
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
	if err := vmstat.Wait(); err != nil {
		t.Fatal(err)
	}
	cancel()

	lines := strings.Split(strings.TrimSpace(vmOut.String()), "\n")
	header := strings.Fields(lines[1])
	last := strings.Fields(lines[len(lines)-1])
	col := func(name string) float64 {
		for i, h := range header {
			if h == name {
				v, _ := strconv.ParseFloat(last[i], 64)
				return v
			}
		}
		t.Fatalf("vmstat has no %s column", name)
		return 0
	}
	c := CPUBetween(prev, cur)
	t.Logf("%-22s %14s %14s %9s", "reading", "watchtower", "tool", "diff")
	points := func(name string, ours, theirs float64) {
		diff := ours - theirs
		t.Logf("%-22s %14.1f %14.1f %8.1fpt", name, ours, theirs, diff)
		if math.Abs(diff) > 2 {
			t.Errorf("%s: watchtower %.1f%%, vmstat %.0f%%, more than 2 points apart", name, ours, theirs)
		}
	}
	points("vmstat us", c.User, col("us"))
	points("vmstat sy", c.System, col("sy"))
	points("vmstat id", c.Idle, col("id"))
	points("vmstat wa", c.IOWait, col("wa"))
	points("vmstat st", c.Steal, col("st"))

	bytes := func(name string, ours, theirs, scale float64) {
		diff := 0.0
		if scale > 0 {
			diff = 100 * math.Abs(ours-theirs) / scale
		}
		t.Logf("%-22s %14.0f %14.0f %8.3f%%", name, ours, theirs, diff)
		if diff > 2 {
			t.Errorf("%s: watchtower %.0f, tool %.0f, %.3f%% apart", name, ours, theirs, diff)
		}
	}

	freeOut, err := exec.Command("free", "-b").Output()
	if err != nil {
		t.Fatal(err)
	}
	mem := map[string][]float64{}
	for _, line := range strings.Split(string(freeOut), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && strings.HasSuffix(f[0], ":") {
			for _, s := range f[1:] {
				v, _ := strconv.ParseFloat(s, 64)
				mem[f[0]] = append(mem[f[0]], v)
			}
		}
	}
	if len(mem["Mem:"]) < 6 || len(mem["Swap:"]) < 2 {
		t.Fatalf("unexpected free output:\n%s", freeOut)
	}
	total := mem["Mem:"][0]
	ours := func(metric string) float64 { return valueOf(t, second, metric) }
	// Free and shared move by megabytes between two reads, so they are measured against total memory.
	bytes("free total", ours("host.mem.total_bytes"), mem["Mem:"][0], mem["Mem:"][0])
	bytes("free used", ours("host.mem.used_bytes"), mem["Mem:"][1], mem["Mem:"][1])
	bytes("free free (of total)", ours("host.mem.free_bytes"), mem["Mem:"][2], total)
	bytes("free shared (of total)", ours("host.mem.shared_bytes"), mem["Mem:"][3], total)
	bytes("free buff/cache", ours("host.mem.buffers_bytes")+ours("host.mem.cached_bytes"), mem["Mem:"][4], mem["Mem:"][4])
	bytes("free available", ours("host.mem.available_bytes"), mem["Mem:"][5], mem["Mem:"][5])
	bytes("free swap total", ours("host.mem.swap_total_bytes"), mem["Swap:"][0], max(mem["Swap:"][0], 1))
	bytes("free swap used", ours("host.mem.swap_used_bytes"), mem["Swap:"][1], max(mem["Swap:"][0], 1))

	slow, err := h.Slow()
	if err != nil {
		t.Fatal(err)
	}
	mounts := labelsOf(slow, "host.fs.size_bytes", "mount")
	if len(mounts) == 0 {
		t.Fatal("no real filesystems found")
	}
	for _, mount := range mounts {
		out, err := exec.Command("df", "-B1", "--output=size,used,avail,itotal,iavail", mount).Output()
		if err != nil {
			t.Fatal(err)
		}
		dl := strings.Split(strings.TrimSpace(string(out)), "\n")
		f := strings.Fields(dl[len(dl)-1])
		var df [5]float64
		for i := range df {
			df[i], _ = strconv.ParseFloat(f[i], 64)
		}
		fsVal := func(metric string) float64 {
			for _, s := range slow {
				if s.Metric == metric && labelValue(s, "mount") == mount {
					return s.Value
				}
			}
			t.Fatalf("no %s for %s", metric, mount)
			return 0
		}
		bytes("df size "+mount, fsVal("host.fs.size_bytes"), df[0], df[0])
		bytes("df used "+mount, fsVal("host.fs.used_bytes"), df[1], df[0])
		bytes("df avail "+mount, fsVal("host.fs.avail_bytes"), df[2], df[0])
		bytes("df inodes "+mount, fsVal("host.fs.inodes"), df[3], df[3])
		bytes("df inodes free "+mount, fsVal("host.fs.inodes_free"), df[4], df[3])
	}
}

func BenchmarkLiveFast(b *testing.B) {
	h := NewHost()
	for b.Loop() {
		if _, err := h.Fast(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLiveSlow(b *testing.B) {
	h := NewHost()
	for b.Loop() {
		if _, err := h.Slow(); err != nil {
			b.Fatal(err)
		}
	}
}
