package collect

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Snapshot is one Fast collection and when it was taken.
type Snapshot struct {
	At      time.Time
	Samples []Sample
}

func (s Snapshot) index() map[string]Sample {
	m := make(map[string]Sample, len(s.Samples))
	for _, x := range s.Samples {
		m[x.Key()] = x
	}
	return m
}

// CPUPercent splits CPU time between two snapshots the way vmstat does: us is user plus nice, sy is
// system plus irq plus softirq.
type CPUPercent struct {
	User, System, Idle, IOWait, Steal float64
}

func CPUBetween(prev, cur Snapshot) CPUPercent {
	a, b := prev.index(), cur.index()
	d := func(mode string) float64 {
		k := Sample{Metric: "host.cpu.seconds", Labels: []Label{label("mode", mode)}}.Key()
		return b[k].Value - a[k].Value
	}
	user, nice, system, idle := d("user"), d("nice"), d("system"), d("idle")
	iowait, irq, softirq, steal := d("iowait"), d("irq"), d("softirq"), d("steal")
	total := user + nice + system + idle + iowait + irq + softirq + steal
	if total <= 0 {
		return CPUPercent{}
	}
	pct := func(v float64) float64 { return 100 * v / total }
	return CPUPercent{
		User: pct(user + nice), System: pct(system + irq + softirq), Idle: pct(idle),
		IOWait: pct(iowait), Steal: pct(steal),
	}
}

// Rate is the per-second change of a counter between two snapshots.
func Rate(prev, cur Snapshot, s Sample) float64 {
	dt := cur.At.Sub(prev.At).Seconds()
	p, ok := prev.index()[s.Key()]
	if !ok || dt <= 0 || s.Value < p.Value {
		return 0
	}
	return (s.Value - p.Value) / dt
}

func labelValue(s Sample, name string) string {
	for _, l := range s.Labels {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

// Print writes the human view behind watchtower-agent --print: gauges as read, counters as rates.
func Print(w io.Writer, prev, cur Snapshot, slow, inventory []Sample) {
	byMetric := map[string][]Sample{}
	for _, s := range append(append(slices.Clone(cur.Samples), slow...), inventory...) {
		byMetric[s.Metric] = append(byMetric[s.Metric], s)
	}
	one := func(metric string) float64 {
		if xs := byMetric[metric]; len(xs) > 0 {
			return xs[0].Value
		}
		return 0
	}
	has := func(metric string) bool { return len(byMetric[metric]) > 0 }
	// opt formats the fields whose metric this platform sends: a Mac has no procs.running or shared memory.
	opt := func(pairs ...string) string {
		var b strings.Builder
		for i := 0; i+1 < len(pairs); i += 2 {
			if has(pairs[i+1]) {
				fmt.Fprintf(&b, "  %s %.0f", pairs[i], one(pairs[i+1]))
			}
		}
		return b.String()
	}

	for _, s := range byMetric["host.info"] {
		fmt.Fprintf(w, "host       kernel %s, %s, %s", labelValue(s, "kernel"), labelValue(s, "os"), labelValue(s, "arch"))
		for _, k := range []string{"cpu", "model"} {
			if v := labelValue(s, k); v != "" {
				fmt.Fprintf(w, ", %s", v)
			}
		}
		fmt.Fprintln(w)
	}
	c := CPUBetween(prev, cur)
	fmt.Fprintf(w, "cpu        us %.1f%%  sy %.1f%%  id %.1f%%  wa %.1f%%  st %.1f%%  (%d cpus, over %.2fs)\n",
		c.User, c.System, c.Idle, c.IOWait, c.Steal, int(one("host.cpu.count")), cur.At.Sub(prev.At).Seconds())
	fmt.Fprintf(w, "load       %.2f %.2f %.2f%s\n",
		one("host.load.1"), one("host.load.5"), one("host.load.15"), opt("running", "host.procs.running", "blocked", "host.procs.blocked"))

	var psi []string
	for _, s := range byMetric["host.pressure.avg10"] {
		psi = append(psi, fmt.Sprintf("%s %s %.2f", labelValue(s, "resource"), labelValue(s, "kind"), s.Value))
	}
	if len(psi) > 0 {
		fmt.Fprintf(w, "pressure   avg10: %s\n", strings.Join(psi, ", "))
	}

	fmt.Fprintf(w, "memory     total %.0f  used %.0f  free %.0f%s  buff/cache %.0f  available %.0f%s (bytes)\n",
		one("host.mem.total_bytes"), one("host.mem.used_bytes"), one("host.mem.free_bytes"), opt("shared", "host.mem.shared_bytes"),
		one("host.mem.buffers_bytes")+one("host.mem.cached_bytes"), one("host.mem.available_bytes"),
		opt("wired", "host.mem.wired_bytes", "compressed", "host.mem.compressed_bytes"))
	if has("host.mem.pressure_level") {
		fmt.Fprintf(w, "pressure   memory level %.0f (1 normal, 2 warn, 4 critical)\n", one("host.mem.pressure_level"))
	}
	fmt.Fprintf(w, "swap       total %.0f  used %.0f (bytes)\n", one("host.mem.swap_total_bytes"), one("host.mem.swap_used_bytes"))
	if has("host.battery.percent") {
		state := "on power"
		if one("host.battery.on_battery") == 1 {
			state = "on battery"
		}
		if one("host.battery.charging") == 1 {
			state += ", charging"
		}
		fmt.Fprintf(w, "battery    %.0f%%, %s\n", one("host.battery.percent"), state)
	}

	for _, s := range byMetric["host.net.rx_bytes"] {
		iface := labelValue(s, "iface")
		tx := find(byMetric["host.net.tx_bytes"], "iface", iface)
		fmt.Fprintf(w, "net %-6s rx %.0f B/s  tx %.0f B/s\n", iface, Rate(prev, cur, s), Rate(prev, cur, tx))
	}
	for _, s := range byMetric["host.disk.read_bytes"] {
		dev := labelValue(s, "device")
		wr := find(byMetric["host.disk.written_bytes"], "device", dev)
		busy := find(byMetric["host.disk.busy_seconds"], "device", dev)
		fmt.Fprintf(w, "disk %-5s read %.0f B/s  write %.0f B/s  busy %.1f%%\n",
			dev, Rate(prev, cur, s), Rate(prev, cur, wr), 100*Rate(prev, cur, busy))
	}
	for _, s := range byMetric["host.fs.size_bytes"] {
		mount := labelValue(s, "mount")
		fmt.Fprintf(w, "fs %-8s %s %s  size %.0f  used %.0f  avail %.0f  inodes %.0f free %.0f (bytes)\n",
			mount, labelValue(s, "device"), labelValue(s, "fstype"), s.Value,
			find(byMetric["host.fs.used_bytes"], "mount", mount).Value,
			find(byMetric["host.fs.avail_bytes"], "mount", mount).Value,
			find(byMetric["host.fs.inodes"], "mount", mount).Value,
			find(byMetric["host.fs.inodes_free"], "mount", mount).Value)
	}

	if has("host.procs.total") {
		var states []string
		for _, s := range sortedBy(byMetric["host.procs.count"], "state") {
			states = append(states, fmt.Sprintf("%s %.0f", labelValue(s, "state"), s.Value))
		}
		fmt.Fprintf(w, "processes  %.0f: %s  files open %.0f of %.0f\n",
			one("host.procs.total"), strings.Join(states, ", "), one("host.files.open"), one("host.files.max"))
	}
	fmt.Fprintf(w, "uptime     %.0fs\n", one("host.uptime_seconds"))
	for _, s := range byMetric["host.process.cpu_ratio"] {
		fmt.Fprintf(w, "top cpu    %-16s %.3f cores\n", labelValue(s, "name"), s.Value)
	}
	for _, s := range byMetric["host.process.rss_bytes"] {
		fmt.Fprintf(w, "top rss    %-16s %.0f bytes\n", labelValue(s, "name"), s.Value)
	}
}

func find(xs []Sample, name, value string) Sample {
	for _, s := range xs {
		if labelValue(s, name) == value {
			return s
		}
	}
	return Sample{}
}

func sortedBy(xs []Sample, name string) []Sample {
	out := slices.Clone(xs)
	slices.SortFunc(out, func(a, b Sample) int { return cmp.Compare(labelValue(a, name), labelValue(b, name)) })
	return out
}
