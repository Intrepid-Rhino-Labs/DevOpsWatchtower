package collect

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FSStat is what statfs reports for one filesystem, in bytes and inodes.
type FSStat struct {
	Size, Free, Avail uint64
	Files, FilesFree  uint64
}

// TopProcesses is how many process names the agent reports by CPU and, separately, by RSS.
const TopProcesses = 10

// realFSTypes are the filesystems worth a disk-space series. Everything else in /proc/self/mounts is
// virtual (proc, tmpfs, cgroup), a container layer (overlay) or a read-only image (squashfs for snaps).
var realFSTypes = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true, "f2fs": true,
	"vfat": true, "exfat": true, "ntfs": true, "ntfs3": true, "jfs": true, "nfs": true, "nfs4": true,
	"cifs": true, "smb3": true, "fuseblk": true,
}

// Host reads host metrics under Root, which is "/" on a live host and a fixture directory in tests.
type Host struct {
	Root     string
	PageSize uint64
	Statfs   func(path string) (FSStat, error)
	Now      func() time.Time
	// InventoryLabels go on host.info beside what the host itself shows, such as the EC2 instance type.
	InventoryLabels []Label

	prevCPU map[int]float64
	prevAt  time.Time
	// sys, on a platform without /proc (macOS), is where samples come from instead of files under Root.
	sys system
}

func NewHost() *Host {
	h := &Host{Root: "/", PageSize: uint64(os.Getpagesize()), Statfs: statfs, Now: time.Now}
	if newSystem != nil {
		h.sys = newSystem()
	}
	return h
}

func (h *Host) read(path string) ([]byte, error) {
	return os.ReadFile(filepath.Join(h.Root, path))
}

// Fast returns the groups sampled every second: CPU, load, pressure, memory, network and disk IO.
func (h *Host) Fast() ([]Sample, error) {
	if h.sys != nil {
		return h.sys.fast()
	}
	var out []Sample
	var errs []error

	if data, err := h.read("proc/stat"); err != nil {
		errs = append(errs, err)
	} else if st, err := parseStat(data); err != nil {
		errs = append(errs, err)
	} else {
		c := st.CPU
		for _, m := range []struct {
			mode string
			v    float64
		}{
			{"user", c.User}, {"nice", c.Nice}, {"system", c.System}, {"idle", c.Idle},
			{"iowait", c.IOWait}, {"irq", c.IRQ}, {"softirq", c.SoftIRQ}, {"steal", c.Steal},
		} {
			out = append(out, counter("host.cpu.seconds", m.v, label("mode", m.mode)))
		}
		out = append(out,
			gauge("host.cpu.count", float64(st.CPUCount)),
			counter("host.context_switches", float64(st.ContextSwitches)),
			counter("host.forks", float64(st.Forks)),
			gauge("host.procs.running", float64(st.ProcsRunning)),
			gauge("host.procs.blocked", float64(st.ProcsBlocked)),
		)
	}

	if data, err := h.read("proc/loadavg"); err != nil {
		errs = append(errs, err)
	} else if l, err := parseLoadavg(data); err != nil {
		errs = append(errs, err)
	} else {
		out = append(out, gauge("host.load.1", l.Load1), gauge("host.load.5", l.Load5), gauge("host.load.15", l.Load15))
	}

	for _, res := range []string{"cpu", "memory", "io"} {
		data, err := h.read("proc/pressure/" + res)
		if errors.Is(err, fs.ErrNotExist) {
			continue // kernels before 4.20, or PSI turned off at boot
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		p, err := parsePressure(data)
		if err != nil {
			errs = append(errs, fmt.Errorf("pressure %s: %w", res, err))
			continue
		}
		out = append(out,
			gauge("host.pressure.avg10", p.SomeAvg10, label("resource", res), label("kind", "some")),
			counter("host.pressure.stall_seconds", p.SomeTotalSecs, label("resource", res), label("kind", "some")),
		)
		if p.HasFull {
			out = append(out,
				gauge("host.pressure.avg10", p.FullAvg10, label("resource", res), label("kind", "full")),
				counter("host.pressure.stall_seconds", p.FullTotalSecs, label("resource", res), label("kind", "full")),
			)
		}
	}

	if data, err := h.read("proc/meminfo"); err != nil {
		errs = append(errs, err)
	} else if m, err := parseMeminfo(data); err != nil {
		errs = append(errs, err)
	} else {
		out = append(out,
			gauge("host.mem.total_bytes", float64(m.Total)),
			gauge("host.mem.free_bytes", float64(m.Free)),
			gauge("host.mem.available_bytes", float64(m.Available)),
			gauge("host.mem.used_bytes", float64(m.Used())),
			gauge("host.mem.buffers_bytes", float64(m.Buffers)),
			gauge("host.mem.cached_bytes", float64(m.Cached+m.SReclaimable)),
			gauge("host.mem.shared_bytes", float64(m.Shmem)),
			gauge("host.mem.swap_total_bytes", float64(m.SwapTotal)),
			gauge("host.mem.swap_used_bytes", float64(m.SwapUsed())),
		)
	}

	if data, err := h.read("proc/net/dev"); err != nil {
		errs = append(errs, err)
	} else if devs, err := parseNetDev(data); err != nil {
		errs = append(errs, err)
	} else {
		for _, d := range devs {
			if !wantInterface(d.Name) {
				continue
			}
			l := label("iface", d.Name)
			out = append(out,
				counter("host.net.rx_bytes", float64(d.RxBytes), l),
				counter("host.net.tx_bytes", float64(d.TxBytes), l),
				counter("host.net.rx_packets", float64(d.RxPackets), l),
				counter("host.net.tx_packets", float64(d.TxPackets), l),
				counter("host.net.rx_errors", float64(d.RxErrors), l),
				counter("host.net.tx_errors", float64(d.TxErrors), l),
				counter("host.net.rx_drops", float64(d.RxDrops), l),
				counter("host.net.tx_drops", float64(d.TxDrops), l),
			)
		}
	}

	if data, err := h.read("proc/diskstats"); err != nil {
		errs = append(errs, err)
	} else if disks, err := parseDiskstats(data); err != nil {
		errs = append(errs, err)
	} else {
		for _, d := range disks {
			if !h.wholeDisk(d.Name) {
				continue
			}
			l := label("device", d.Name)
			out = append(out,
				counter("host.disk.reads", float64(d.Reads), l),
				counter("host.disk.writes", float64(d.Writes), l),
				counter("host.disk.read_bytes", float64(d.ReadBytes), l),
				counter("host.disk.written_bytes", float64(d.WriteBytes), l),
				counter("host.disk.busy_seconds", d.BusySecs, l),
			)
		}
	}
	return out, errors.Join(errs...)
}

// wantInterface drops loopback and the host side of container veth pairs, whose traffic the container
// collection will report per container.
func wantInterface(name string) bool {
	return name != "lo" && !strings.HasPrefix(name, "veth")
}

// wholeDisk keeps devices listed in /sys/block, which has whole disks and not partitions, minus loop and
// RAM devices.
func (h *Host) wholeDisk(name string) bool {
	if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
		return false
	}
	_, err := os.Stat(filepath.Join(h.Root, "sys/block", name))
	return err == nil
}

// Slow returns the groups sampled every 10 seconds: filesystems, processes, file handles and uptime.
func (h *Host) Slow() ([]Sample, error) {
	if h.sys != nil {
		return h.sys.slow()
	}
	var out []Sample
	var errs []error

	fsSamples, err := h.filesystems()
	out = append(out, fsSamples...)
	errs = append(errs, err)

	procSamples, err := h.processes()
	out = append(out, procSamples...)
	errs = append(errs, err)

	if data, err := h.read("proc/sys/fs/file-nr"); err != nil {
		errs = append(errs, err)
	} else if open, maxFiles, err := parseFileNr(data); err != nil {
		errs = append(errs, err)
	} else {
		out = append(out, gauge("host.files.open", float64(open)), gauge("host.files.max", float64(maxFiles)))
	}

	if data, err := h.read("proc/uptime"); err != nil {
		errs = append(errs, err)
	} else if up, err := parseUptime(data); err != nil {
		errs = append(errs, err)
	} else {
		out = append(out, gauge("host.uptime_seconds", up))
	}
	return out, errors.Join(errs...)
}

func (h *Host) filesystems() ([]Sample, error) {
	data, err := h.read("proc/self/mounts")
	if err != nil {
		return nil, err
	}
	// The same device often appears at several points (bind mounts, a container's /etc/hosts); report it
	// once, at its shortest mount point.
	byDevice := map[string]Mount{}
	for _, m := range parseMounts(data) {
		if !realFSTypes[m.FSType] {
			continue
		}
		if prev, ok := byDevice[m.Source]; !ok || len(m.Point) < len(prev.Point) {
			byDevice[m.Source] = m
		}
	}
	mounts := make([]Mount, 0, len(byDevice))
	for _, m := range byDevice {
		mounts = append(mounts, m)
	}
	slices.SortFunc(mounts, func(a, b Mount) int { return cmp.Compare(a.Point, b.Point) })

	var out []Sample
	var errs []error
	for _, m := range mounts {
		st, err := h.Statfs(m.Point)
		if err != nil {
			errs = append(errs, fmt.Errorf("statfs %s: %w", m.Point, err))
			continue
		}
		ls := []Label{label("mount", m.Point), label("device", m.Source), label("fstype", m.FSType)}
		out = append(out,
			gauge("host.fs.size_bytes", float64(st.Size), ls...),
			gauge("host.fs.free_bytes", float64(st.Free), ls...),
			gauge("host.fs.avail_bytes", float64(st.Avail), ls...),
			gauge("host.fs.used_bytes", float64(sub(st.Size, st.Free)), ls...),
			gauge("host.fs.inodes", float64(st.Files), ls...),
			gauge("host.fs.inodes_free", float64(st.FilesFree), ls...),
		)
	}
	return out, errors.Join(errs...)
}

var stateNames = map[byte]string{
	'R': "running", 'S': "sleeping", 'D': "disk_sleep", 'Z': "zombie", 'T': "stopped", 't': "stopped", 'I': "idle",
}

type procUse struct {
	name string
	cpu  float64 // cores used over the interval since the previous call
	rss  uint64
}

// processes counts processes by state and reports the top names by CPU and by RSS. Processes are grouped
// by executable name, never argv, so arguments that hold secrets never leave the host. CPU needs two calls:
// the first only records where each process stands.
func (h *Host) processes() ([]Sample, error) {
	entries, err := os.ReadDir(filepath.Join(h.Root, "proc"))
	if err != nil {
		return nil, err
	}
	now := h.Now()
	elapsed := now.Sub(h.prevAt).Seconds()
	havePrev := h.prevCPU != nil && elapsed > 0

	states := map[string]int{}
	for _, s := range stateNames {
		states[s] = 0
	}
	states["other"] = 0
	byName := map[string]*procUse{}
	cpuNow := map[int]float64{}
	total := 0

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join("proc", e.Name())
		data, err := h.read(dir + "/stat")
		if err != nil {
			continue // the process exited between listing and reading
		}
		ps, err := parseProcStat(data)
		if err != nil {
			continue
		}
		total++
		if name, ok := stateNames[ps.State]; ok {
			states[name]++
		} else {
			states["other"]++
		}
		cpuNow[pid] = ps.CPUSecs

		u := byName[ps.Comm]
		if u == nil {
			u = &procUse{name: ps.Comm}
			byName[ps.Comm] = u
		}
		if havePrev {
			// A pid missing from the previous call started during the interval, so all its time counts.
			used := ps.CPUSecs - h.prevCPU[pid]
			if used > 0 {
				u.cpu += used / elapsed
			}
		}
		if statm, err := h.read(dir + "/statm"); err == nil {
			if pages, err := parseStatmResident(statm); err == nil {
				u.rss += pages * h.PageSize
			}
		}
	}
	h.prevCPU, h.prevAt = cpuNow, now

	out := []Sample{gauge("host.procs.total", float64(total))}
	for _, name := range slices.Sorted(maps.Keys(states)) {
		out = append(out, gauge("host.procs.count", float64(states[name]), label("state", name)))
	}
	uses := make([]*procUse, 0, len(byName))
	for _, u := range byName {
		uses = append(uses, u)
	}
	if havePrev {
		slices.SortFunc(uses, func(a, b *procUse) int {
			return cmp.Or(cmp.Compare(b.cpu, a.cpu), cmp.Compare(a.name, b.name))
		})
		for _, u := range uses[:min(TopProcesses, len(uses))] {
			out = append(out, gauge("host.process.cpu_ratio", u.cpu, label("name", u.name)))
		}
	}
	slices.SortFunc(uses, func(a, b *procUse) int {
		return cmp.Or(cmp.Compare(b.rss, a.rss), cmp.Compare(a.name, b.name))
	})
	for _, u := range uses[:min(TopProcesses, len(uses))] {
		out = append(out, gauge("host.process.rss_bytes", float64(u.rss), label("name", u.name)))
	}
	return out, nil
}

// Inventory is sent at start and every so often after: kernel, distribution, architecture, CPU model and
// any InventoryLabels, as labels of a constant series.
func (h *Host) Inventory() []Sample {
	if h.sys != nil {
		return h.sys.inventory(h.InventoryLabels)
	}
	kernel := "unknown"
	if data, err := h.read("proc/sys/kernel/osrelease"); err == nil {
		kernel = strings.TrimSpace(string(data))
	}
	osName := "unknown"
	if data, err := h.read("etc/os-release"); err == nil {
		if v := parseOSRelease(data); v != "" {
			osName = v
		}
	}
	labels := []Label{label("kernel", kernel), label("os", osName), label("arch", runtime.GOARCH)}
	if data, err := h.read("proc/cpuinfo"); err == nil {
		if model := parseCPUModel(data); model != "" {
			labels = append(labels, label("cpu", model))
		}
	}
	labels = append(labels, h.InventoryLabels...)
	out := []Sample{gauge("host.info", 1, labels...)}
	if data, err := h.read("proc/stat"); err == nil {
		if st, err := parseStat(data); err == nil {
			out = append(out, gauge("host.boot_time_seconds", float64(st.BootTime)))
		}
	}
	return out
}

// Self reports the agent's own CPU time and RSS, so its footprint shows next to the host it watches.
func (h *Host) Self() []Sample {
	if h.sys != nil {
		return h.sys.self()
	}
	var out []Sample
	if data, err := h.read("proc/self/stat"); err == nil {
		if ps, err := parseProcStat(data); err == nil {
			out = append(out, counter("watchtower.agent.cpu_seconds", ps.CPUSecs))
		}
	}
	if data, err := h.read("proc/self/statm"); err == nil {
		if pages, err := parseStatmResident(data); err == nil {
			out = append(out, gauge("watchtower.agent.rss_bytes", float64(pages*h.PageSize)))
		}
	}
	return out
}

// armParts names the Arm CPU cores /proc/cpuinfo shows only as a part number, by implementer and part:
// AWS Graviton2 is Neoverse N1, Graviton3 Neoverse V1, Graviton4 Neoverse V2.
var armParts = map[string]string{
	"0x41/0xd0c": "Arm Neoverse N1",
	"0x41/0xd40": "Arm Neoverse V1",
	"0x41/0xd4f": "Arm Neoverse V2",
	"0x41/0xd49": "Arm Neoverse N2",
	"0x41/0xd08": "Arm Cortex-A72",
	"0x41/0xd0b": "Arm Cortex-A76",
}

// parseCPUModel gives the CPU's name: x86's "model name", or an Arm core named from its implementer and
// part. Empty when neither is there.
func parseCPUModel(data []byte) string {
	var implementer, part string
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "model name":
			if v != "" {
				return v
			}
		case "CPU implementer":
			if implementer == "" {
				implementer = v
			}
		case "CPU part":
			if part == "" {
				part = v
			}
		}
	}
	if implementer == "" || part == "" {
		return ""
	}
	if name, ok := armParts[implementer+"/"+part]; ok {
		return name
	}
	return "Arm " + implementer + "/" + part
}
