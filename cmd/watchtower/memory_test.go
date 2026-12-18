package main

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

func TestMemoryLimitFromCgroupThenMachine(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))
	root := t.TempDir() + "/"
	write := func(path, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(root+path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/meminfo", "MemTotal:         931840 kB\nMemFree:  1 kB\n")
	write("proc/self/cgroup", "0::/system.slice/watchtower.service\n")
	unit := "sys/fs/cgroup/system.slice/watchtower.service/"
	write(unit+"memory.high", "max\n")
	write(unit+"memory.max", "max\n")

	// No cgroup limit: three quarters of the machine.
	if got, from := memoryLimit(root); got != 931840<<10/4*3 || from != "machine memory" {
		t.Errorf("no cgroup limit: %d from %q", got, from)
	}
	// MemoryHigh set: 90% of it, and the runtime uses it.
	write(unit+"memory.high", "762000000\n")
	if got, from := memoryLimit(root); got != 762000000/10*9 || from != "cgroup memory.high" || debug.SetMemoryLimit(-1) != got {
		t.Errorf("memory.high: %d from %q", got, from)
	}
	// Only MemoryMax set.
	write(unit+"memory.high", "max\n")
	write(unit+"memory.max", "800000000\n")
	if got, from := memoryLimit(root); got != 800000000/10*9 || from != "cgroup memory.max" {
		t.Errorf("memory.max: %d from %q", got, from)
	}
}

func TestHeapPeakKeepsTheLargestSinceTheLastTake(t *testing.T) {
	p := newHeapPeak()
	p.sample(time.Now())
	before := p.top
	big := make([]byte, 64<<20)
	big[len(big)-1] = 1
	at := time.Now()
	p.sample(at)
	top, when := p.take()
	if top < before+60<<20 || !when.Equal(at) {
		t.Errorf("peak %d MB at %v, want at least %d MB at %v", top>>20, when, (before+60<<20)>>20, at)
	}
	runtime.KeepAlive(big)
	big = nil
	runtime.GC()
	p.take() // the line after the peak still starts from it
	if next, _ := p.take(); next >= top {
		t.Errorf("after take and GC the peak is %d MB, still the old %d MB", next>>20, top>>20)
	}
}
