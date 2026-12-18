//go:build darwin && cgo

package collect

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/ps/IOPowerSources.h>
#include <IOKit/ps/IOPSKeys.h>
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/processor_info.h>
#include <sys/sysctl.h>
#include <sys/socket.h>
#include <net/if.h>
#include <net/if_mib.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

// One send right to the host port, kept: mach_host_self() hands out a new reference each call.
static mach_port_t wt_host(void) {
	static mach_port_t host = MACH_PORT_NULL;
	if (host == MACH_PORT_NULL) host = mach_host_self();
	return host;
}

// wt_cpu adds up every core's ticks by state: user, system, idle, nice.
static int wt_cpu(uint64_t out[4], int *ncpu) {
	natural_t n;
	processor_info_array_t info;
	mach_msg_type_number_t cnt;
	if (host_processor_info(wt_host(), PROCESSOR_CPU_LOAD_INFO, &n, &info, &cnt) != KERN_SUCCESS) return -1;
	processor_cpu_load_info_t load = (processor_cpu_load_info_t)info;
	memset(out, 0, 4 * sizeof(uint64_t));
	for (natural_t i = 0; i < n; i++) {
		out[0] += load[i].cpu_ticks[CPU_STATE_USER];
		out[1] += load[i].cpu_ticks[CPU_STATE_SYSTEM];
		out[2] += load[i].cpu_ticks[CPU_STATE_IDLE];
		out[3] += load[i].cpu_ticks[CPU_STATE_NICE];
	}
	*ncpu = (int)n;
	vm_deallocate(mach_task_self(), (vm_address_t)info, cnt * sizeof(integer_t));
	return 0;
}

// wt_vm fills page size, free, active, inactive, speculative, wired, internal, purgeable, external and
// compressor pages.
static int wt_vm(uint64_t out[10]) {
	vm_statistics64_data_t vs;
	mach_msg_type_number_t cnt = HOST_VM_INFO64_COUNT;
	if (host_statistics64(wt_host(), HOST_VM_INFO64, (host_info64_t)&vs, &cnt) != KERN_SUCCESS) return -1;
	vm_size_t ps;
	if (host_page_size(wt_host(), &ps) != KERN_SUCCESS) return -1;
	out[0] = ps; out[1] = vs.free_count; out[2] = vs.active_count; out[3] = vs.inactive_count;
	out[4] = vs.speculative_count; out[5] = vs.wire_count; out[6] = vs.internal_page_count;
	out[7] = vs.purgeable_count; out[8] = vs.external_page_count; out[9] = vs.compressor_page_count;
	return 0;
}

static int wt_swap(uint64_t *total, uint64_t *used) {
	struct xsw_usage x;
	size_t len = sizeof(x);
	if (sysctlbyname("vm.swapusage", &x, &len, NULL, 0) != 0) return -1;
	*total = x.xsu_total;
	*used = x.xsu_used;
	return 0;
}

typedef struct {
	char name[IFNAMSIZ];
	uint64_t ibytes, obytes, ipackets, opackets, ierrors, oerrors, iqdrops;
} wt_if;

// wt_ifs reads every interface's 64-bit counters from the interface MIB, as netstat -ib does. The
// routing socket's NET_RT_IFLIST2 hands an unprivileged process only the low 32 bits, which wrap every
// 4 GB, and so does getifaddrs.
static int wt_ifs(wt_if *out, int max) {
	struct if_nameindex *names = if_nameindex();
	if (names == NULL) return -1;
	int n = 0;
	for (struct if_nameindex *p = names; p->if_index != 0 && n < max; p++) {
		int mib[6] = {CTL_NET, PF_LINK, NETLINK_GENERIC, IFMIB_IFDATA, (int)p->if_index, IFDATA_GENERAL};
		struct ifmibdata md;
		size_t len = sizeof(md);
		if (sysctl(mib, 6, &md, &len, NULL, 0) != 0) continue; // gone since if_nameindex
		strlcpy(out[n].name, md.ifmd_name, IFNAMSIZ);
		out[n].ibytes = md.ifmd_data.ifi_ibytes;
		out[n].obytes = md.ifmd_data.ifi_obytes;
		out[n].ipackets = md.ifmd_data.ifi_ipackets;
		out[n].opackets = md.ifmd_data.ifi_opackets;
		out[n].ierrors = md.ifmd_data.ifi_ierrors;
		out[n].oerrors = md.ifmd_data.ifi_oerrors;
		out[n].iqdrops = md.ifmd_data.ifi_iqdrops;
		n++;
	}
	if_freenameindex(names);
	return n;
}

// wt_battery reads the internal battery: 1 when there is one, 0 when not (a desktop Mac), -1 on error.
static int wt_battery(double *percent, int *charging, int *on_battery) {
	CFTypeRef info = IOPSCopyPowerSourcesInfo();
	if (info == NULL) return -1;
	CFArrayRef list = IOPSCopyPowerSourcesList(info);
	if (list == NULL) { CFRelease(info); return -1; }
	int found = 0;
	for (CFIndex i = 0; i < CFArrayGetCount(list) && !found; i++) {
		CFDictionaryRef d = IOPSGetPowerSourceDescription(info, CFArrayGetValueAtIndex(list, i));
		if (d == NULL) continue;
		CFStringRef type = CFDictionaryGetValue(d, CFSTR(kIOPSTypeKey));
		if (type == NULL || CFStringCompare(type, CFSTR(kIOPSInternalBatteryType), 0) != kCFCompareEqualTo) continue;
		int cur = 0, max = 0;
		CFNumberRef n = CFDictionaryGetValue(d, CFSTR(kIOPSCurrentCapacityKey));
		if (n != NULL) CFNumberGetValue(n, kCFNumberIntType, &cur);
		n = CFDictionaryGetValue(d, CFSTR(kIOPSMaxCapacityKey));
		if (n != NULL) CFNumberGetValue(n, kCFNumberIntType, &max);
		*percent = max > 0 ? 100.0 * cur / max : cur;
		CFBooleanRef c = CFDictionaryGetValue(d, CFSTR(kIOPSIsChargingKey));
		*charging = c != NULL && CFBooleanGetValue(c);
		CFStringRef state = CFDictionaryGetValue(d, CFSTR(kIOPSPowerSourceStateKey));
		*on_battery = state != NULL && CFStringCompare(state, CFSTR(kIOPSBatteryPowerValue), 0) == kCFCompareEqualTo;
		found = 1;
	}
	CFRelease(list);
	CFRelease(info);
	return found;
}

static int64_t wt_rss(void) {
	mach_task_basic_info_data_t info;
	mach_msg_type_number_t cnt = MACH_TASK_BASIC_INFO_COUNT;
	if (task_info(mach_task_self(), MACH_TASK_BASIC_INFO, (task_info_t)&info, &cnt) != KERN_SUCCESS) return -1;
	return (int64_t)info.resident_size;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	newSystem = func() system { return &darwinSystem{ticksPerSec: float64(C.sysconf(C._SC_CLK_TCK))} }
}

type darwinSystem struct {
	ticksPerSec float64
}

func (d *darwinSystem) fast() ([]Sample, error) {
	var out []Sample
	var errs []error

	var ticks [4]C.uint64_t
	var ncpu C.int
	if C.wt_cpu(&ticks[0], &ncpu) != 0 {
		errs = append(errs, errors.New("host_processor_info failed"))
	} else {
		out = append(out, cpuSamples(cpuTicks{User: uint64(ticks[0]), System: uint64(ticks[1]), Idle: uint64(ticks[2]), Nice: uint64(ticks[3])}, d.ticksPerSec, int(ncpu))...)
	}

	var load [3]C.double
	if C.getloadavg(&load[0], 3) != 3 {
		errs = append(errs, errors.New("getloadavg failed"))
	} else {
		out = append(out, gauge("host.load.1", float64(load[0])), gauge("host.load.5", float64(load[1])), gauge("host.load.15", float64(load[2])))
	}

	if s, err := memory(); err != nil {
		errs = append(errs, err)
	} else {
		out = append(out, s...)
	}
	// 1 normal, 2 warn, 4 critical: how short of memory macOS itself judges the Mac to be.
	if level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil {
		out = append(out, gauge("host.mem.pressure_level", float64(level)))
	}

	var ifs [64]C.wt_if
	if n := C.wt_ifs(&ifs[0], C.int(len(ifs))); n < 0 {
		errs = append(errs, errors.New("if_nameindex failed"))
	} else {
		counters := make([]ifaceCounters, int(n))
		for i := range counters {
			f := ifs[i]
			counters[i] = ifaceCounters{Name: C.GoString(&f.name[0]),
				RxBytes: uint64(f.ibytes), TxBytes: uint64(f.obytes), RxPackets: uint64(f.ipackets), TxPackets: uint64(f.opackets),
				RxErrors: uint64(f.ierrors), TxErrors: uint64(f.oerrors), RxDrop: uint64(f.iqdrops)}
		}
		out = append(out, netSamples(counters)...)
	}

	var pct C.double
	var charging, onBattery C.int
	switch C.wt_battery(&pct, &charging, &onBattery) {
	case 1:
		out = append(out, batterySamples(battery{Percent: float64(pct), Charging: charging != 0, OnBattery: onBattery != 0})...)
	case -1:
		errs = append(errs, errors.New("IOPSCopyPowerSourcesInfo failed"))
	}
	return out, errors.Join(errs...)
}

func memory() ([]Sample, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return nil, fmt.Errorf("hw.memsize: %w", err)
	}
	var v [10]C.uint64_t
	if C.wt_vm(&v[0]) != 0 {
		return nil, errors.New("host_statistics64 failed")
	}
	vm := vmStats{PageSize: uint64(v[0]), Free: uint64(v[1]), Active: uint64(v[2]), Inactive: uint64(v[3]), Speculative: uint64(v[4]),
		Wired: uint64(v[5]), Internal: uint64(v[6]), Purgeable: uint64(v[7]), External: uint64(v[8]), Compressed: uint64(v[9])}
	var swapTotal, swapUsed C.uint64_t
	if C.wt_swap(&swapTotal, &swapUsed) != 0 {
		return nil, errors.New("vm.swapusage failed")
	}
	return memSamples(total, vm, uint64(swapTotal), uint64(swapUsed)), nil
}

func (d *darwinSystem) slow() ([]Sample, error) {
	var out []Sample
	var errs []error
	mounts, err := getfsstat()
	if err != nil {
		errs = append(errs, err)
	}
	for _, m := range pickMacFilesystems(mounts) {
		out = append(out, fsSamples(m)...)
	}
	if boot, err := unix.SysctlTimeval("kern.boottime"); err != nil {
		errs = append(errs, fmt.Errorf("kern.boottime: %w", err))
	} else {
		out = append(out, gauge("host.uptime_seconds", time.Since(time.Unix(boot.Unix())).Seconds()))
	}
	return out, errors.Join(errs...)
}

func getfsstat() ([]macMount, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, fmt.Errorf("getfsstat: %w", err)
	}
	buf := make([]unix.Statfs_t, n+4)
	n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT)
	if err != nil {
		return nil, fmt.Errorf("getfsstat: %w", err)
	}
	out := make([]macMount, 0, n)
	for _, st := range buf[:n] {
		bs := uint64(st.Bsize)
		out = append(out, macMount{
			Point: unix.ByteSliceToString(st.Mntonname[:]), Device: unix.ByteSliceToString(st.Mntfromname[:]),
			FSType:   unix.ByteSliceToString(st.Fstypename[:]),
			ReadOnly: st.Flags&unix.MNT_RDONLY != 0, NoBrowse: st.Flags&unix.MNT_DONTBROWSE != 0,
			Stat: FSStat{Size: st.Blocks * bs, Free: st.Bfree * bs, Avail: st.Bavail * bs, Files: st.Files, FilesFree: st.Ffree},
		})
	}
	return out, nil
}

func (d *darwinSystem) inventory(extra []Label) []Sample {
	str := func(name string) string {
		v, err := unix.Sysctl(name)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(v)
	}
	kernel := str("kern.osrelease")
	if kernel == "" {
		kernel = "unknown"
	}
	labels := []Label{label("kernel", kernel), label("os", macOSName(str("kern.osproductversion"))), label("arch", runtime.GOARCH)}
	if cpu := str("machdep.cpu.brand_string"); cpu != "" {
		labels = append(labels, label("cpu", cpu))
	}
	if model := str("hw.model"); model != "" {
		labels = append(labels, label("model", model))
	}
	labels = append(labels, extra...)
	out := []Sample{gauge("host.info", 1, labels...)}
	if boot, err := unix.SysctlTimeval("kern.boottime"); err == nil {
		sec, _ := boot.Unix()
		out = append(out, gauge("host.boot_time_seconds", float64(sec)))
	}
	return out
}

func (d *darwinSystem) self() []Sample {
	var out []Sample
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		cpu := time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
		out = append(out, counter("watchtower.agent.cpu_seconds", cpu.Seconds()))
	}
	if rss := C.wt_rss(); rss >= 0 {
		out = append(out, gauge("watchtower.agent.rss_bytes", float64(rss)))
	}
	return out
}

func statfs(path string) (FSStat, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FSStat{}, err
	}
	bs := uint64(st.Bsize)
	return FSStat{Size: st.Blocks * bs, Free: st.Bfree * bs, Avail: st.Bavail * bs, Files: st.Files, FilesFree: st.Ffree}, nil
}

// Supported says whether this build collects anything.
const Supported = true
