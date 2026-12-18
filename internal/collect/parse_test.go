package collect

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "vm", path))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestParseStat(t *testing.T) {
	st, err := parseStat(fixture(t, "proc/stat"))
	if err != nil {
		t.Fatal(err)
	}
	want := CPUTimes{User: 752.21, System: 524.08, Idle: 66629.60, IOWait: 37.04, SoftIRQ: 61.55}
	got := st.CPU
	if !near(got.User, want.User) || !near(got.System, want.System) || !near(got.Idle, want.Idle) ||
		!near(got.IOWait, want.IOWait) || !near(got.SoftIRQ, want.SoftIRQ) || got.Nice != 0 || got.Steal != 0 {
		t.Errorf("cpu = %+v, want %+v", got, want)
	}
	if st.CPUCount != 6 || st.ContextSwitches != 37653651 || st.BootTime != 1794464979 || st.Forks != 264360 {
		t.Errorf("stat = %+v", st)
	}
	if st.ProcsRunning != 1 || st.ProcsBlocked != 0 {
		t.Errorf("procs running %d blocked %d", st.ProcsRunning, st.ProcsBlocked)
	}
	if _, err := parseStat([]byte("intr 1 2\n")); err == nil {
		t.Error("stat without a cpu line parsed")
	}
}

func TestParseMeminfo(t *testing.T) {
	m, err := parseMeminfo(fixture(t, "proc/meminfo"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Total != 6051768*1024 || m.Free != 83240*1024 || m.Available != 4976364*1024 {
		t.Errorf("meminfo = %+v", m)
	}
	if m.Used() != (6051768-4976364)*1024 {
		t.Errorf("used = %d", m.Used())
	}
	if m.BuffCache() != (256212+4652572+391920)*1024 {
		t.Errorf("buff/cache = %d", m.BuffCache())
	}
	swap, err := parseMeminfo([]byte("MemTotal: 100 kB\nMemAvailable: 40 kB\nSwapTotal: 50 kB\nSwapFree: 20 kB\n"))
	if err != nil {
		t.Fatal(err)
	}
	if swap.SwapUsed() != 30*1024 {
		t.Errorf("swap used = %d", swap.SwapUsed())
	}
}

func TestParseLoadavgAndUptime(t *testing.T) {
	l, err := parseLoadavg(fixture(t, "proc/loadavg"))
	if err != nil || l != (Loadavg{0.38, 0.24, 0.19}) {
		t.Errorf("loadavg = %+v, %v", l, err)
	}
	up, err := parseUptime(fixture(t, "proc/uptime"))
	if err != nil || up != 11375.11 {
		t.Errorf("uptime = %v, %v", up, err)
	}
	open, maxFiles, err := parseFileNr(fixture(t, "proc/sys/fs/file-nr"))
	if err != nil || open != 1472 || maxFiles != math.MaxInt64 {
		t.Errorf("file-nr = %d %d %v", open, maxFiles, err)
	}
}

func TestParsePressure(t *testing.T) {
	p, err := parsePressure(fixture(t, "proc/pressure/cpu"))
	if err != nil {
		t.Fatal(err)
	}
	if p.SomeAvg10 != 0.50 || !near(p.SomeTotalSecs, 43.283730) || !p.HasFull || p.FullTotalSecs != 0 {
		t.Errorf("cpu pressure = %+v", p)
	}
	// Kernels before 5.13 write no full line for cpu.
	p, err = parsePressure([]byte("some avg10=1.25 avg60=0.00 avg300=0.00 total=2000000\n"))
	if err != nil || p.HasFull || p.SomeAvg10 != 1.25 || p.SomeTotalSecs != 2 {
		t.Errorf("some-only pressure = %+v, %v", p, err)
	}
}

func TestParseNetDev(t *testing.T) {
	devs, err := parseNetDev(fixture(t, "proc/net/dev"))
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 9 {
		t.Fatalf("got %d interfaces, want 9", len(devs))
	}
	eth := devs[1]
	if eth.Name != "eth0" || eth.RxBytes != 2087131810 || eth.RxPackets != 3154792 || eth.TxBytes != 452887740 || eth.TxPackets != 1274563 {
		t.Errorf("eth0 = %+v", eth)
	}
}

func TestParseDiskstats(t *testing.T) {
	disks, err := parseDiskstats(fixture(t, "proc/diskstats"))
	if err != nil {
		t.Fatal(err)
	}
	var vda DiskStat
	for _, d := range disks {
		if d.Name == "vda" {
			vda = d
		}
	}
	want := DiskStat{Name: "vda", Reads: 7710, ReadBytes: 1025197 * 512, Writes: 6804, WriteBytes: 127067 * 512, BusySecs: 2.661}
	if vda != want {
		t.Errorf("vda = %+v, want %+v", vda, want)
	}
}

func TestParseMountsUnescapes(t *testing.T) {
	ms := parseMounts([]byte("/dev/sdb1 /mnt/my\\040disk ext4 rw 0 0\noverlay / overlay rw 0 0\n"))
	if len(ms) != 2 || ms[0].Point != "/mnt/my disk" || ms[1].FSType != "overlay" {
		t.Errorf("mounts = %+v", ms)
	}
}

func TestParseProcStatOddComm(t *testing.T) {
	// A comm may hold spaces and parentheses; only the last ')' ends it.
	line := "4242 (tmux: (srv) x) S 1 4242 4242 0 -1 4194560 100 0 0 0 250 50 0 0 20 0 1 0 100 1000 200\n"
	ps, err := parseProcStat([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if ps.Comm != "tmux: (srv) x" || ps.State != 'S' || ps.CPUSecs != 3.0 {
		t.Errorf("proc stat = %+v", ps)
	}
	if _, err := parseProcStat([]byte("4242 broken")); err == nil {
		t.Error("stat without comm parsed")
	}
}

func TestParseOSRelease(t *testing.T) {
	if got := parseOSRelease(fixture(t, "etc/os-release")); got != "Debian GNU/Linux 12 (bookworm)" {
		t.Errorf("os = %q", got)
	}
	if got := parseOSRelease([]byte("NAME=Ubuntu\nVERSION_ID=\"24.04\"\n")); got != "Ubuntu 24.04" {
		t.Errorf("os = %q", got)
	}
}
