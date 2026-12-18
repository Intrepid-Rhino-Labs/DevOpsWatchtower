package collect

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func fixtureHost() *Host {
	return &Host{
		Root:     filepath.Join("testdata", "vm"),
		PageSize: 4096,
		Statfs: func(path string) (FSStat, error) {
			return FSStat{Size: 100 << 30, Free: 60 << 30, Avail: 55 << 30, Files: 6_000_000, FilesFree: 5_000_000}, nil
		},
		Now: func() time.Time { return time.Unix(1794476354, 0) },
	}
}

func labelsOf(samples []Sample, metric, name string) []string {
	var out []string
	for _, s := range samples {
		if s.Metric == metric {
			out = append(out, labelValue(s, name))
		}
	}
	return out
}

func valueOf(t *testing.T, samples []Sample, metric string, labels ...Label) float64 {
	t.Helper()
	key := Sample{Metric: metric, Labels: labels}.Key()
	for _, s := range samples {
		if s.Key() == key {
			return s.Value
		}
	}
	t.Fatalf("no series %s", key)
	return 0
}

func TestFastFixture(t *testing.T) {
	samples, err := fixtureHost().Fast()
	if err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(samples, "host.cpu.seconds", "mode"); len(got) != 8 {
		t.Errorf("cpu modes = %v", got)
	}
	if got, want := labelsOf(samples, "host.net.rx_bytes", "iface"), []string{"eth0", "docker0", "br-1d77ca7f31c1", "br-795cc34170cd"}; !slices.Equal(got, want) {
		t.Errorf("interfaces = %v, want %v (lo and veth dropped)", got, want)
	}
	if got, want := labelsOf(samples, "host.disk.reads", "device"), []string{"vda", "vdb", "vdc"}; !slices.Equal(got, want) {
		t.Errorf("disks = %v, want %v (partitions and loop dropped)", got, want)
	}
	if got := labelsOf(samples, "host.pressure.avg10", "resource"); len(got) != 6 {
		t.Errorf("pressure series = %v", got)
	}
	if v := valueOf(t, samples, "host.mem.used_bytes"); v != (6051768-4976364)*1024 {
		t.Errorf("used = %v", v)
	}
	if v := valueOf(t, samples, "host.disk.written_bytes", label("device", "vdb")); v != 20180984*512 {
		t.Errorf("vdb written = %v", v)
	}
	if v := valueOf(t, samples, "host.cpu.seconds", label("mode", "idle")); !near(v, 66629.60) {
		t.Errorf("idle = %v", v)
	}
}

func TestSlowFixture(t *testing.T) {
	h := fixtureHost()
	samples, err := h.Slow()
	if err != nil {
		t.Fatal(err)
	}
	// /dev/vdb1 is bind-mounted three times and must be reported once; overlay, tmpfs, proc and the
	// virtiofs share are not real filesystems here.
	if got := labelsOf(samples, "host.fs.size_bytes", "mount"); !slices.Equal(got, []string{"/etc/hosts"}) {
		t.Errorf("filesystems = %v", got)
	}
	if v := valueOf(t, samples, "host.fs.used_bytes", label("mount", "/etc/hosts"), label("device", "/dev/vdb1"), label("fstype", "ext4")); v != 40<<30 {
		t.Errorf("fs used = %v", v)
	}
	if v := valueOf(t, samples, "host.procs.total"); v != 40 {
		t.Errorf("processes = %v", v)
	}
	if v := valueOf(t, samples, "host.procs.count", label("state", "idle")); v != 21 {
		t.Errorf("idle processes = %v", v)
	}
	rss := labelsOf(samples, "host.process.rss_bytes", "name")
	if len(rss) != TopProcesses || rss[0] != "beam.smp" || rss[1] != "dockerd" {
		t.Errorf("top rss = %v", rss)
	}
	if v := valueOf(t, samples, "host.process.rss_bytes", label("name", "containerd-shim")); v != (3087+2839)*4096 {
		t.Errorf("containerd-shim rss = %v, want both processes summed", v)
	}
	if got := labelsOf(samples, "host.process.cpu_ratio", "name"); len(got) != 0 {
		t.Errorf("first call reported cpu for %v", got)
	}
	if v := valueOf(t, samples, "host.files.open"); v != 1472 {
		t.Errorf("open files = %v", v)
	}
}

func writeProc(t *testing.T, root string, pid, comm string, ticks int) {
	t.Helper()
	dir := filepath.Join(root, "proc", pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := pid + " (" + comm + ") R 1 1 1 0 -1 0 0 0 0 0 " + strconv.Itoa(ticks) + " 0 0 0 20 0 1 0 1 1 1\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "statm"), []byte("10 5 0 0 0 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProcessCPUBetweenCalls(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, "10", "busy", 100)
	writeProc(t, root, "11", "quiet", 100)
	now := time.Unix(1000, 0)
	h := &Host{Root: root, PageSize: 4096, Now: func() time.Time { return now }}
	if _, err := h.processes(); err != nil {
		t.Fatal(err)
	}
	// Over 10 s, busy uses 15 s of CPU (1.5 cores), quiet 1 s, and a new process 2 s.
	writeProc(t, root, "10", "busy", 1600)
	writeProc(t, root, "11", "quiet", 200)
	writeProc(t, root, "12", "busy", 200)
	now = now.Add(10 * time.Second)
	samples, err := h.processes()
	if err != nil {
		t.Fatal(err)
	}
	if v := valueOf(t, samples, "host.process.cpu_ratio", label("name", "busy")); !near(v, 1.7) {
		t.Errorf("busy = %v cores, want 1.7", v)
	}
	if v := valueOf(t, samples, "host.process.cpu_ratio", label("name", "quiet")); !near(v, 0.1) {
		t.Errorf("quiet = %v cores, want 0.1", v)
	}
	if got := labelsOf(samples, "host.process.cpu_ratio", "name"); !slices.Equal(got, []string{"busy", "quiet"}) {
		t.Errorf("order = %v", got)
	}
}

func TestMissingPressureIsNotAnError(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"proc/stat", "proc/loadavg", "proc/meminfo", "proc/net/dev", "proc/diskstats"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), fixture(t, f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	samples, err := (&Host{Root: root}).Fast()
	if err != nil {
		t.Fatalf("Fast without /proc/pressure: %v", err)
	}
	if got := labelsOf(samples, "host.pressure.avg10", "resource"); len(got) != 0 {
		t.Errorf("pressure series without the files: %v", got)
	}
}

func TestMissingStatIsAnError(t *testing.T) {
	if _, err := (&Host{Root: t.TempDir()}).Fast(); err == nil {
		t.Error("Fast with no /proc succeeded")
	}
}

func TestInventory(t *testing.T) {
	inv := fixtureHost().Inventory()
	if labelValue(inv[0], "kernel") != "6.8.0-117-generic" || labelValue(inv[0], "os") != "Debian GNU/Linux 12 (bookworm)" {
		t.Errorf("inventory = %+v", inv)
	}
	if v := valueOf(t, inv, "host.boot_time_seconds"); v != 1794464979 {
		t.Errorf("boot time = %v", v)
	}
}

func TestCPUBetweenMatchesVmstatColumns(t *testing.T) {
	snap := func(at int64, user, system, idle, iowait, softirq, steal float64) Snapshot {
		s := []Sample{}
		for mode, v := range map[string]float64{"user": user, "nice": 0, "system": system, "idle": idle, "iowait": iowait, "irq": 0, "softirq": softirq, "steal": steal} {
			s = append(s, counter("host.cpu.seconds", v, label("mode", mode)))
		}
		return Snapshot{At: time.Unix(at, 0), Samples: s}
	}
	got := CPUBetween(snap(0, 10, 5, 100, 1, 1, 0), snap(1, 12, 6, 105, 1, 2, 1))
	want := CPUPercent{User: 20, System: 20, Idle: 50, IOWait: 0, Steal: 10}
	if !near(got.User, want.User) || !near(got.System, want.System) || !near(got.Idle, want.Idle) || !near(got.Steal, want.Steal) {
		t.Errorf("cpu = %+v, want %+v", got, want)
	}
}

func TestSeriesPerHostFitsSizing(t *testing.T) {
	h := fixtureHost()
	fast, err := h.Fast()
	if err != nil {
		t.Fatal(err)
	}
	h.Slow()
	slow, err := h.Slow()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fast) + len(slow) + len(h.Inventory()); n > 200 {
		t.Errorf("%d series for one host, over the plan's 200", n)
	}
}

func TestSelf(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, "self", "watchtower-agen", 250)
	samples := (&Host{Root: root, PageSize: 4096}).Self()
	if v := valueOf(t, samples, "watchtower.agent.cpu_seconds"); v != 2.5 {
		t.Errorf("cpu = %v", v)
	}
	if v := valueOf(t, samples, "watchtower.agent.rss_bytes"); v != 5*4096 {
		t.Errorf("rss = %v", v)
	}
}

func TestParseCPUModel(t *testing.T) {
	cases := []struct{ name, cpuinfo, want string }{
		{"x86 model name", "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R) Platinum 8259CL CPU @ 2.50GHz\n\nprocessor\t: 1\nmodel name\t: Intel(R) Xeon(R) Platinum 8259CL CPU @ 2.50GHz\n", "Intel(R) Xeon(R) Platinum 8259CL CPU @ 2.50GHz"},
		{"Graviton2", "processor\t: 0\nBogoMIPS\t: 243.75\nFeatures\t: fp asimd\nCPU implementer\t: 0x41\nCPU architecture: 8\nCPU variant\t: 0x3\nCPU part\t: 0xd0c\nCPU revision\t: 1\n", "Arm Neoverse N1"},
		{"Graviton3", "processor\t: 0\nCPU implementer\t: 0x41\nCPU part\t: 0xd40\n", "Arm Neoverse V1"},
		{"Graviton4", "processor\t: 0\nCPU implementer\t: 0x41\nCPU part\t: 0xd4f\n", "Arm Neoverse V2"},
		{"unknown Arm core", "CPU implementer\t: 0x61\nCPU part\t: 0x022\n", "Arm 0x61/0x022"},
		{"nothing to go on", "processor\t: 0\nBogoMIPS\t: 50.00\n", ""},
	}
	for _, c := range cases {
		if got := parseCPUModel([]byte(c.cpuinfo)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInventoryCarriesExtraLabels(t *testing.T) {
	h := fixtureHost()
	h.InventoryLabels = []Label{label("instance_type", "t4g.small")}
	inv := h.Inventory()
	if labelValue(inv[0], "instance_type") != "t4g.small" || labelValue(inv[0], "kernel") != "6.8.0-117-generic" {
		t.Errorf("inventory = %+v", inv[0])
	}
}
