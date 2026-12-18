package collect

import (
	"regexp"
	"slices"
	"strings"
)

// The macOS collector reads the system through a thin layer of system calls (host_darwin.go) that
// returns the plain values below. Turning them into samples happens here, with no build tag, so it is
// tested on every platform with recorded values.

// system is a source of host samples other than /proc: the macOS collector. A Host with one uses it in
// place of reading files under Root.
type system interface {
	fast() ([]Sample, error)
	slow() ([]Sample, error)
	inventory(extra []Label) []Sample
	self() []Sample
}

// newSystem, when set by a platform file, makes the system NewHost uses.
var newSystem func() system

// cpuTicks are the CPU ticks of every core added together, by state, as host_processor_info counts them.
type cpuTicks struct {
	User, System, Idle, Nice uint64
}

// cpuSamples turns ticks into host.cpu.seconds by mode, as /proc/stat's are on Linux.
func cpuSamples(t cpuTicks, ticksPerSec float64, ncpu int) []Sample {
	secs := func(v uint64) float64 { return float64(v) / ticksPerSec }
	return []Sample{
		counter("host.cpu.seconds", secs(t.User), label("mode", "user")),
		counter("host.cpu.seconds", secs(t.System), label("mode", "system")),
		counter("host.cpu.seconds", secs(t.Idle), label("mode", "idle")),
		counter("host.cpu.seconds", secs(t.Nice), label("mode", "nice")),
		gauge("host.cpu.count", float64(ncpu)),
	}
}

// vmStats is host_statistics64(HOST_VM_INFO64), in pages of PageSize bytes.
type vmStats struct {
	PageSize                                   uint64
	Free, Active, Inactive, Speculative, Wired uint64
	// Internal pages are anonymous memory (apps); Purgeable ones an app has said may be dropped;
	// External ones are file-backed (cached files); Compressed is the compressor's own pages.
	Internal, Purgeable, External, Compressed uint64
}

// memSamples gives host.mem.* the way Activity Monitor counts: used is app memory (internal pages
// that are not purgeable), wired memory and the compressor's pages; cached is file-backed pages, which
// macOS drops when it needs room, so available is what is not used.
func memSamples(total uint64, v vmStats, swapTotal, swapUsed uint64) []Sample {
	app := v.Internal - min(v.Purgeable, v.Internal)
	used := min((app+v.Wired+v.Compressed)*v.PageSize, total)
	return []Sample{
		gauge("host.mem.total_bytes", float64(total)),
		gauge("host.mem.used_bytes", float64(used)),
		gauge("host.mem.available_bytes", float64(total-used)),
		gauge("host.mem.free_bytes", float64(v.Free*v.PageSize)),
		gauge("host.mem.cached_bytes", float64((v.External+v.Purgeable)*v.PageSize)),
		gauge("host.mem.wired_bytes", float64(v.Wired*v.PageSize)),
		gauge("host.mem.compressed_bytes", float64(v.Compressed*v.PageSize)),
		gauge("host.mem.swap_total_bytes", float64(swapTotal)),
		gauge("host.mem.swap_used_bytes", float64(swapUsed)),
	}
}

// ifaceCounters is one network interface's counters from the routing socket's if_data64.
type ifaceCounters struct {
	Name                       string
	RxBytes, TxBytes           uint64
	RxPackets, TxPackets       uint64
	RxErrors, TxErrors, RxDrop uint64
}

// macSkipInterfaces are prefixes of macOS interfaces that are not the machine's own traffic: loopback,
// VPN tunnels, Apple's peer-to-peer Wi-Fi, bridges and the like. Their bytes are counted again on the
// interface they ride on.
var macSkipInterfaces = []string{"lo", "utun", "awdl", "llw", "bridge", "anpi", "gif", "stf", "ap"}

func wantMacInterface(name string) bool {
	for _, p := range macSkipInterfaces {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

func netSamples(ifaces []ifaceCounters) []Sample {
	var out []Sample
	for _, d := range ifaces {
		if !wantMacInterface(d.Name) {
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
			counter("host.net.rx_drops", float64(d.RxDrop), l),
		)
	}
	return out
}

// macMount is one entry of getfsstat.
type macMount struct {
	Point, Device, FSType string
	ReadOnly, NoBrowse    bool
	Stat                  FSStat
}

// macDataVolume is where macOS mounts the startup disk's writable volume; the fleet shows it as "/".
const macDataVolume = "/System/Volumes/Data"

// macFSTypes are the filesystems worth a disk-space series on a Mac: local disks and network shares.
var macFSTypes = map[string]bool{
	"apfs": true, "hfs": true, "msdos": true, "exfat": true, "ntfs": true, "ufsd_NTFS": true,
	"smbfs": true, "nfs": true, "afpfs": true, "webdav": true,
}

var apfsContainer = regexp.MustCompile(`^/dev/(disk\d+)s\d+`)

// pickMacFilesystems chooses what to report from getfsstat, so the disk total matches the Mac's disks:
//   - the startup disk once, as its Data volume shown at "/" (the system volume is a sealed read-only
//     snapshot, and Preboot, VM, Recovery and Update are mounted nobrowse);
//   - every other disk once per APFS container, since all volumes of a container report the container's
//     size and free space; its mount label names every volume in it, such as
//     "/Volumes/Backup + /Volumes/Overflow", so no one volume looks like the whole disk;
//   - network shares, each on its own;
//   - nothing read-only or nobrowse besides the Data volume: Time Machine's local snapshots, disk images
//     such as Xcode's simulators, and system volumes.
func pickMacFilesystems(mounts []macMount) []macMount {
	var out []macMount
	containers := map[string]bool{}
	for _, m := range mounts {
		if m.Point == macDataVolume {
			m.Point = "/"
			out = append(out, m)
			if c := apfsContainer.FindStringSubmatch(m.Device); c != nil {
				containers[c[1]] = true
			}
		}
	}
	sorted := slices.Clone(mounts)
	slices.SortFunc(sorted, func(a, b macMount) int { return strings.Compare(a.Point, b.Point) })
	byContainer := map[string]int{} // container -> its entry in out
	for _, m := range sorted {
		if m.Point == macDataVolume || !macFSTypes[m.FSType] || m.ReadOnly || m.NoBrowse || m.Stat.Size == 0 {
			continue
		}
		if c := apfsContainer.FindStringSubmatch(m.Device); c != nil && m.FSType == "apfs" {
			if containers[c[1]] {
				continue // the startup disk's container, shown as "/"
			}
			if i, ok := byContainer[c[1]]; ok {
				out[i].Point += " + " + m.Point
				continue
			}
			byContainer[c[1]] = len(out)
			m.Device = "/dev/" + c[1]
		}
		out = append(out, m)
	}
	return out
}

func fsSamples(m macMount) []Sample {
	ls := []Label{label("mount", m.Point), label("device", m.Device), label("fstype", m.FSType)}
	st := m.Stat
	return []Sample{
		gauge("host.fs.size_bytes", float64(st.Size), ls...),
		gauge("host.fs.free_bytes", float64(st.Free), ls...),
		gauge("host.fs.avail_bytes", float64(st.Avail), ls...),
		gauge("host.fs.used_bytes", float64(sub(st.Size, st.Free)), ls...),
		gauge("host.fs.inodes", float64(st.Files), ls...),
		gauge("host.fs.inodes_free", float64(st.FilesFree), ls...),
	}
}

// macOSName is the os label for a Mac: "macOS 15.1", from kern.osproductversion.
func macOSName(productVersion string) string {
	if productVersion == "" {
		return "macOS"
	}
	return "macOS " + productVersion
}

// battery is the Mac's internal battery from IOKit's power sources.
type battery struct {
	Percent             float64
	Charging, OnBattery bool
}

// batterySamples gives host.battery.*: percent charged, and 1 or 0 for charging and for running on it.
func batterySamples(b battery) []Sample {
	flag := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	return []Sample{
		gauge("host.battery.percent", b.Percent),
		gauge("host.battery.charging", flag(b.Charging)),
		gauge("host.battery.on_battery", flag(b.OnBattery)),
	}
}
