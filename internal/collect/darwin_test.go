package collect

import (
	"slices"
	"testing"
)

// The mounts of a MacBook Pro (macOS 26) with an external SSD holding two APFS volumes, one a Time
// Machine destination, as getfsstat gave them.
var macMounts = []macMount{
	{Point: "/", Device: "/dev/disk3s1s1", FSType: "apfs", ReadOnly: true, Stat: FSStat{Size: 494e9, Free: 92e9}},
	{Point: "/dev", Device: "devfs", FSType: "devfs", NoBrowse: true, Stat: FSStat{Size: 200e3}},
	{Point: "/System/Volumes/VM", Device: "/dev/disk3s6", FSType: "apfs", NoBrowse: true, Stat: FSStat{Size: 494e9, Free: 92e9}},
	{Point: "/System/Volumes/Preboot", Device: "/dev/disk3s2", FSType: "apfs", NoBrowse: true, Stat: FSStat{Size: 494e9, Free: 92e9}},
	{Point: "/System/Volumes/Update", Device: "/dev/disk3s4", FSType: "apfs", NoBrowse: true, Stat: FSStat{Size: 494e9, Free: 92e9}},
	{Point: "/System/Volumes/xarts", Device: "/dev/disk1s2", FSType: "apfs", NoBrowse: true, Stat: FSStat{Size: 524e6, Free: 500e6}},
	{Point: "/System/Volumes/Data", Device: "/dev/disk3s5", FSType: "apfs", NoBrowse: true, Stat: FSStat{Size: 494e9, Free: 92e9, Avail: 92e9}},
	{Point: "/System/Volumes/Data/home", Device: "map auto_home", FSType: "autofs", NoBrowse: true},
	{Point: "/Library/Developer/CoreSimulator/Volumes/iOS_23D8133", Device: "/dev/disk7s1", FSType: "apfs", ReadOnly: true, NoBrowse: true, Stat: FSStat{Size: 20e9, Free: 1e9}},
	{Point: "/Volumes/Overflow", Device: "/dev/disk5s1", FSType: "apfs", Stat: FSStat{Size: 1000e9, Free: 394e9}},
	{Point: "/Volumes/Backup", Device: "/dev/disk5s3", FSType: "apfs", Stat: FSStat{Size: 1000e9, Free: 394e9}},
	{Point: "/Volumes/com.apple.TimeMachine.localsnapshots/Backups.backupdb/Mac/2026-11-27-215900/Data",
		Device: "com.apple.TimeMachine.2026-11-27-215900.local@/dev/disk3s5", FSType: "apfs", ReadOnly: true, NoBrowse: true, Stat: FSStat{Size: 494e9}},
	{Point: "/Volumes/share", Device: "//me@nas/share", FSType: "smbfs", Stat: FSStat{Size: 4e12, Free: 3e12}},
	{Point: "/Volumes/USB", Device: "/dev/disk9s1", FSType: "msdos", Stat: FSStat{Size: 32e9, Free: 30e9}},
}

func TestPickMacFilesystems(t *testing.T) {
	got := pickMacFilesystems(macMounts)
	var points []string
	for _, m := range got {
		points = append(points, m.Point+" "+m.Device)
	}
	want := []string{
		"/ /dev/disk3s5", // the startup disk once, as its Data volume
		"/Volumes/Backup + /Volumes/Overflow /dev/disk5", // one container, both its volumes named
		"/Volumes/USB /dev/disk9s1",
		"/Volumes/share //me@nas/share",
	}
	if !slices.Equal(points, want) {
		t.Errorf("picked\n%q\nwant\n%q", points, want)
	}
}

func TestMemSamplesCountLikeActivityMonitor(t *testing.T) {
	const page = 16384
	// 16 GB Mac: 400k internal pages of which 50k purgeable, 150k wired, 200k compressed, 160k external.
	v := vmStats{PageSize: page, Free: 26000, Wired: 150000, Internal: 400000, Purgeable: 50000, External: 160000, Compressed: 200000}
	got := map[string]float64{}
	for _, s := range memSamples(16<<30, v, 7<<30, 6<<30) {
		got[s.Metric] = s.Value
	}
	used := float64((350000 + 150000 + 200000) * page)
	if got["host.mem.used_bytes"] != used || got["host.mem.available_bytes"] != float64(16<<30)-used {
		t.Errorf("used %v available %v, want %v and the rest", got["host.mem.used_bytes"], got["host.mem.available_bytes"], used)
	}
	if got["host.mem.cached_bytes"] != float64((160000+50000)*page) || got["host.mem.swap_used_bytes"] != 6<<30 {
		t.Errorf("cached %v swap used %v", got["host.mem.cached_bytes"], got["host.mem.swap_used_bytes"])
	}
	// Used never passes total, whatever the counters say mid-update.
	v.Wired = 1 << 40
	for _, s := range memSamples(16<<30, v, 0, 0) {
		if s.Metric == "host.mem.used_bytes" && s.Value != 16<<30 {
			t.Errorf("used past total: %v", s.Value)
		}
	}
}

func TestCPUSamplesAreSecondsByMode(t *testing.T) {
	got := map[string]float64{}
	for _, s := range cpuSamples(cpuTicks{User: 1000, System: 500, Idle: 8000, Nice: 100}, 100, 10) {
		got[s.Key()] = s.Value
	}
	if got["host.cpu.seconds mode=user"] != 10 || got["host.cpu.seconds mode=idle"] != 80 || got["host.cpu.count"] != 10 {
		t.Errorf("samples %v", got)
	}
}

func TestMacInterfacesAndOSName(t *testing.T) {
	for name, want := range map[string]bool{"en0": true, "en7": true, "lo0": false, "utun3": false, "awdl0": false, "llw0": false, "bridge0": false, "anpi1": false, "ap1": false} {
		if wantMacInterface(name) != want {
			t.Errorf("wantMacInterface(%q) = %v", name, !want)
		}
	}
	if macOSName("15.1") != "macOS 15.1" || macOSName("") != "macOS" {
		t.Errorf("macOSName")
	}
}

func TestMacNetAndFSSamples(t *testing.T) {
	got := map[string]float64{}
	for _, s := range netSamples([]ifaceCounters{{Name: "en0", RxBytes: 151e9, TxBytes: 27e9}, {Name: "utun4", RxBytes: 5}}) {
		got[s.Key()] = s.Value
	}
	if got["host.net.rx_bytes iface=en0"] != 151e9 || got["host.net.tx_bytes iface=en0"] != 27e9 || len(got) != 7 {
		t.Errorf("net samples %v", got)
	}
	got = map[string]float64{}
	for _, s := range fsSamples(macMount{Point: "/", Device: "/dev/disk3s5", FSType: "apfs", Stat: FSStat{Size: 494e9, Free: 92e9, Avail: 90e9}}) {
		got[s.Key()] = s.Value
	}
	if got["host.fs.used_bytes device=/dev/disk3s5 fstype=apfs mount=/"] != 402e9 || got["host.fs.avail_bytes device=/dev/disk3s5 fstype=apfs mount=/"] != 90e9 {
		t.Errorf("fs samples %v", got)
	}
}

func TestBatterySamples(t *testing.T) {
	got := map[string]float64{}
	for _, s := range batterySamples(battery{Percent: 81, OnBattery: true}) {
		got[s.Metric] = s.Value
	}
	if got["host.battery.percent"] != 81 || got["host.battery.charging"] != 0 || got["host.battery.on_battery"] != 1 {
		t.Errorf("battery samples %v", got)
	}
}
