package api

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// Ranges the host page offers, and the tier each reads: raw up to 6 hours, minutes up to 30 days, hours
// beyond.
var hostRanges = map[string]time.Duration{
	"15m": 15 * time.Minute, "1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "3d": 72 * time.Hour,
	"7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour, "1y": 365 * 24 * time.Hour,
	"2y": 2 * 365 * 24 * time.Hour,
}

const chartPoints = 240

// A source is up when it pushed in the last UpWithin, late within LateWithin, and down after that.
const (
	UpWithin   = 30 * time.Second
	LateWithin = 5 * time.Minute
)

// DefaultRawRetention matches the collector's --retention default.
const DefaultRawRetention = 72 * time.Hour

func (s *Server) rawRetention() time.Duration {
	if s.RawRetention > 0 {
		return s.RawRetention
	}
	return DefaultRawRetention
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// series fetches one metric for all sources (source "") or one, grouped by source.
func (s *Server) series(ctx context.Context, metric, source string, from, to time.Time) (map[string][]store.Series, error) {
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric)}
	if source != "" {
		ms = append(ms, labels.MustNewMatcher(labels.MatchEqual, "source", source))
	}
	all, err := s.Store.Query(ctx, from.UnixMilli(), to.UnixMilli(), ms...)
	if err != nil {
		return nil, err
	}
	out := map[string][]store.Series{}
	for _, sr := range all {
		src := sr.Labels.Get("source")
		out[src] = append(out[src], sr)
	}
	return out, nil
}

// grid is a run of equal buckets from start; bucket i covers [start+i*step, start+(i+1)*step).
type grid struct {
	start time.Time
	step  time.Duration
	n     int
}

func (g grid) times() []int64 {
	out := make([]int64, g.n)
	for i := range out {
		out[i] = g.start.Add(time.Duration(i+1) * g.step).UnixMilli()
	}
	return out
}

// last returns each bucket's last sample, or NaN for an empty bucket.
func (g grid) last(pts []store.Point) ([]float64, []int64) {
	v := make([]float64, g.n)
	t := make([]int64, g.n)
	for i := range v {
		v[i] = math.NaN()
	}
	start, step := g.start.UnixMilli(), g.step.Milliseconds()
	for _, p := range pts {
		i := int((p.T - start) / step)
		if i >= 0 && i < g.n {
			v[i], t[i] = p.V, p.T
		}
	}
	return v, t
}

// rate turns a counter's bucket-last values into per-second increases between buckets. A decrease is a
// restart of the counter's source, and that bucket gets no value rather than a negative one.
func (g grid) rate(pts []store.Point) []float64 {
	v, t := g.last(pts)
	out := make([]float64, g.n)
	prev, prevT := math.NaN(), int64(0)
	for i := range v {
		out[i] = math.NaN()
		if math.IsNaN(v[i]) {
			continue
		}
		if !math.IsNaN(prev) && v[i] >= prev && t[i] > prevT {
			out[i] = (v[i] - prev) / (float64(t[i]-prevT) / 1000)
		}
		prev, prevT = v[i], t[i]
	}
	return out
}

func sumInto(dst, add []float64) []float64 {
	if dst == nil {
		return slices.Clone(add)
	}
	for i, v := range add {
		switch {
		case math.IsNaN(v):
		case math.IsNaN(dst[i]):
			dst[i] = v
		default:
			dst[i] += v
		}
	}
	return dst
}

// nullable turns NaN into JSON null.
func nullable(v []float64) []*float64 {
	out := make([]*float64, len(v))
	for i := range v {
		if !math.IsNaN(v[i]) && !math.IsInf(v[i], 0) {
			x := math.Round(v[i]*1000) / 1000
			out[i] = &x
		}
	}
	return out
}

// line is one series' values over a grid.
type line struct {
	labels labels.Labels
	v      []float64
}

// cpuPercent works out busy, iowait and steal percentages per bucket from host.cpu.seconds.
func cpuPercent(g grid, series []store.Series) (busy, iowait, steal []float64) {
	var lines []line
	for _, sr := range series {
		lines = append(lines, line{sr.Labels, g.rate(sr.Points)})
	}
	return cpuFromRates(g.n, lines)
}

// cpuFromRates works the percentages out from per-mode CPU second rates.
func cpuFromRates(n int, rates []line) (busy, iowait, steal []float64) {
	byMode := map[string][]float64{}
	var total []float64
	for _, l := range rates {
		byMode[l.labels.Get("mode")] = l.v
		total = sumInto(total, l.v)
	}
	busy, iowait, steal = make([]float64, n), make([]float64, n), make([]float64, n)
	for i := range busy {
		busy[i], iowait[i], steal[i] = math.NaN(), math.NaN(), math.NaN()
		if total == nil || math.IsNaN(total[i]) || total[i] <= 0 {
			continue
		}
		pct := func(mode string) float64 {
			if r := byMode[mode]; r != nil && !math.IsNaN(r[i]) {
				return 100 * r[i] / total[i]
			}
			return 0
		}
		iowait[i], steal[i] = pct("iowait"), pct("steal")
		busy[i] = 100 - pct("idle") - iowait[i]
	}
	return
}

func lastValue(series []store.Series) float64 {
	v := math.NaN()
	var at int64
	for _, sr := range series {
		if n := len(sr.Points); n > 0 && sr.Points[n-1].T >= at {
			v, at = sr.Points[n-1].V, sr.Points[n-1].T
		}
	}
	return v
}

// uptimeNow is the newest uptime sample carried forward to now, or nil without one.
func uptimeNow(series []store.Series, now time.Time) *float64 {
	var last *store.Point
	for _, sr := range series {
		for i := range sr.Points {
			if p := &sr.Points[i]; !math.IsNaN(p.V) && (last == nil || p.T > last.T) {
				last = p
			}
		}
	}
	if last == nil {
		return nil
	}
	v := math.Round(last.V + max(0, now.Sub(time.UnixMilli(last.T)).Seconds()))
	return &v
}

// newestInfo is the host.info series with the latest sample: an agent that changes its labels (a new
// version adding one) leaves the old series behind until it ages out.
func newestInfo(series []store.Series) (labels.Labels, bool) {
	var best labels.Labels
	var at int64 = -1
	for _, sr := range series {
		if n := len(sr.Points); n > 0 && sr.Points[n-1].T > at {
			best, at = sr.Labels, sr.Points[n-1].T
		}
	}
	return best, at >= 0
}

// hostSpecs is what a host is: its size, not its load.
type hostSpecs struct {
	CPUs       *float64 `json:"cpus"`
	CPUModel   string   `json:"cpu_model,omitempty"`
	InstanceID string   `json:"instance_id,omitempty"`
	// AgentVersion is the agent's own version, from host.info.
	AgentVersion string `json:"agent_version,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
	// Model is the hardware model of a machine that is not a cloud instance, such as a Mac's "Mac17,2".
	Model     string     `json:"model,omitempty"`
	MemTotal  *float64   `json:"mem_total_bytes"`
	SwapTotal *float64   `json:"swap_total_bytes,omitempty"`
	DiskTotal *float64   `json:"disk_total_bytes"`
	Disks     []diskSpec `json:"disks,omitempty"`
}

type diskSpec struct {
	Mount  string   `json:"mount"`
	Device string   `json:"device,omitempty"`
	FSType string   `json:"fstype,omitempty"`
	Size   float64  `json:"size_bytes"`
	Used   *float64 `json:"used_bytes"`
	// Network is a share mounted from elsewhere (NFS, EFS, SMB). It is not the host's own disk, so it stays
	// out of DiskTotal; EFS in particular reports a size of 8 EiB.
	Network bool `json:"network,omitempty"`
}

// networkFSTypes are the filesystem types the agent reports that live on another machine, on Linux and macOS.
var networkFSTypes = map[string]bool{"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "smbfs": true, "afpfs": true, "webdav": true}

// specsFrom builds a host's specs from its latest cpu count, memory and swap totals, filesystem sizes
// and used bytes, and newest host.info.
func specsFrom(cpus, memTotal, swapTotal, fsSize, fsUsed, info []store.Series) hostSpecs {
	sp := hostSpecs{CPUs: one(lastValue(cpus)), MemTotal: one(lastValue(memTotal))}
	if v := lastValue(swapTotal); v > 0 {
		sp.SwapTotal = one(v)
	}
	if lb, ok := newestInfo(info); ok {
		sp.CPUModel, sp.InstanceType, sp.InstanceID = lb.Get("cpu"), lb.Get("instance_type"), lb.Get("instance_id")
		sp.AgentVersion, sp.Model = lb.Get("agent_version"), lb.Get("model")
	}
	total, local := 0.0, false
	for _, sz := range fsSize {
		size := lastValue([]store.Series{sz})
		if math.IsNaN(size) || size <= 0 {
			continue
		}
		d := diskSpec{Mount: sz.Labels.Get("mount"), Device: sz.Labels.Get("device"), FSType: sz.Labels.Get("fstype"), Size: size}
		for _, u := range fsUsed {
			if u.Labels.Get("mount") == d.Mount {
				d.Used = one(lastValue([]store.Series{u}))
			}
		}
		d.Network = networkFSTypes[d.FSType]
		sp.Disks = append(sp.Disks, d)
		if !d.Network {
			total += size
			local = true
		}
	}
	slices.SortFunc(sp.Disks, func(a, b diskSpec) int { return strings.Compare(a.Mount, b.Mount) })
	if local {
		sp.DiskTotal = one(total)
	}
	return sp
}

func lastNonNaN(v []float64) float64 {
	for i := len(v) - 1; i >= 0; i-- {
		if !math.IsNaN(v[i]) {
			return v[i]
		}
	}
	return math.NaN()
}

type fleetRow struct {
	Source string `json:"source"`
	Group  string `json:"group"`
	// Kind is host (the agent's host metrics), probe (the collector's own checks) or app (pushed metrics).
	Kind     string   `json:"kind"`
	Status   string   `json:"status"`
	LastSeen int64    `json:"last_seen_ms"`
	CPU      *float64 `json:"cpu_pct"`
	Mem      *float64 `json:"mem_pct"`
	Disk     *float64 `json:"worst_disk_pct"`
	DiskAt   string   `json:"worst_disk_mount"`
	Net      *float64 `json:"net_bytes_per_s"`
	// Uptime is a host's seconds since boot, now: its last report plus the time since. A host that is down
	// has none, since its clock stopped being known.
	Uptime *float64   `json:"uptime_s"`
	Spark  []*float64 `json:"cpu_spark"`
	// Service is, for an ECS service read through the import, its cluster and tasks.
	Service *serviceInfo `json:"service,omitempty"`
	// Specs is a host's size: CPUs, memory, disks, instance type.
	Specs *hostSpecs `json:"specs,omitempty"`
	// Latest is, for app and probe sources, what they pushed in the last 15 minutes.
	Latest []latestSeries `json:"latest,omitempty"`
	// MustStay is set for a source an admin marked as must stay up. Gone is then what would have retired
	// any other source (its goodbye, or EC2 saying its instance is terminated): it stays listed, down.
	MustStay bool              `json:"must_stay,omitempty"`
	Gone     *store.Retirement `json:"gone,omitempty"`
}

// latestSeries is one pushed series on the fleet page: its last value, or a counter's last rate per
// second, and a 15-minute line.
type latestSeries struct {
	Metric  string            `json:"metric"`
	Labels  map[string]string `json:"labels"`
	Counter bool              `json:"counter,omitempty"`
	Value   *float64          `json:"value"`
	Spark   []*float64        `json:"spark"`
}

// pushedHostMetrics says whether a source sent any host.* series in the last day, so a host that went
// quiet more than 15 minutes ago still counts as a host.
func (s *Server) pushedHostMetrics(ctx context.Context, source string, now time.Time) bool {
	names, err := s.Store.MetricNames(ctx, source, now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "host.") })
}

// serviceInfo is an imported ECS service's cluster, task counts and task definition.
type serviceInfo struct {
	Cluster        string `json:"cluster"`
	TasksRunning   int    `json:"tasks_running"`
	TasksDesired   int    `json:"tasks_desired"`
	TasksPending   int    `json:"tasks_pending"`
	LaunchType     string `json:"launch_type,omitempty"`
	TaskDefinition string `json:"task_definition,omitempty"`
}

// The ECS import writes every few minutes and CloudWatch runs a minute or two behind, so an imported
// service is up while the import wrote in the last ServiceUpWithin.
const (
	ServiceUpWithin   = 5 * time.Minute
	ServiceLateWithin = 15 * time.Minute
)

// kindOf is a source's kind as first worked out, or "" when not yet known.
func (s *Server) kindOf(source string) string {
	if v, ok := s.kinds.Load(source); ok {
		return v.(string)
	}
	return ""
}

// BootMount says whether a mount holds the bootloader (/boot, /boot/efi, a Raspberry Pi's /boot/firmware,
// /efi). These are small and often nearly full by design, so the fleet's fullest disk leaves them out; they
// still show in a host's disks and the disk-space chart, and alarm rules still see them.
func BootMount(mount string) bool {
	return mount == "/boot" || mount == "/efi" || strings.HasPrefix(mount, "/boot/")
}

// LatestShown caps the series an app shows on the fleet page. The probe source is not capped: its
// series are three per probe in the rules file, and the fleet needs every probe's probe.up.
const LatestShown = 12

// latest summarizes what a source pushed over the grid, a counter as its rate.
func (s *Server) latest(ctx context.Context, g grid, source string, to time.Time, limit int) []latestSeries {
	all, err := s.Store.Query(ctx, g.start.Add(-g.step).UnixMilli(), to.UnixMilli(), labels.MustNewMatcher(labels.MatchEqual, "source", source))
	if err != nil {
		s.logger().Error("fleet latest", "source", source, "err", err)
		return nil
	}
	out := []latestSeries{}
	for _, sr := range all {
		// The collector's own bookkeeping, such as watchtower.ingest.seq, is not the app's.
		if strings.HasPrefix(sr.Labels.Get(store.NameLabel), "watchtower.") {
			continue
		}
		ls := latestSeries{Metric: sr.Labels.Get(store.NameLabel), Labels: map[string]string{}, Counter: sr.Labels.Get(store.KindLabel) == "counter"}
		sr.Labels.Range(func(l labels.Label) {
			if !strings.HasPrefix(l.Name, "__") && l.Name != "source" && l.Name != store.KindLabel {
				ls.Labels[l.Name] = l.Value
			}
		})
		var v []float64
		if ls.Counter {
			v = g.rate(sr.Points)
		} else {
			v, _ = g.last(sr.Points)
		}
		ls.Spark = nullable(v)
		ls.Value = one(lastNonNaN(v))
		out = append(out, ls)
	}
	slices.SortFunc(out, func(a, b latestSeries) int {
		if c := strings.Compare(a.Metric, b.Metric); c != 0 {
			return c
		}
		return strings.Compare(fmt.Sprint(a.Labels), fmt.Sprint(b.Labels))
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// RetiredShown is how long the fleet page lists a source after its goodbye.
const RetiredShown = 7 * 24 * time.Hour

type retiredRow struct {
	store.Retirement
	Group    string `json:"group"`
	LastSeen int64  `json:"last_seen_ms"`
}

func one(v float64) *float64 { return nullable([]float64{v})[0] }

// fleet answers the fleet page: one row per source with its latest numbers and a 15-minute CPU line.
func (s *Server) fleet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.now()
	g := grid{start: now.Add(-15 * time.Minute), step: 30 * time.Second, n: 30}
	fetch := func(metric string) map[string][]store.Series {
		m, err := s.series(ctx, metric, "", g.start, now)
		if err != nil {
			s.logger().Error("fleet query", "metric", metric, "err", err)
		}
		return m
	}
	cpu, used, total := fetch("host.cpu.seconds"), fetch("host.mem.used_bytes"), fetch("host.mem.total_bytes")
	fsUsed, fsSize := fetch("host.fs.used_bytes"), fetch("host.fs.size_bytes")
	rx, tx := fetch("host.net.rx_bytes"), fetch("host.net.tx_bytes")
	cpuCount, swapTotal := fetch("host.cpu.count"), fetch("host.mem.swap_total_bytes")
	uptime := fetch("host.uptime_seconds")
	svcCPU, svcMem := fetch(ecsimport.CPUUtilization), fetch(ecsimport.MemoryUtilization)
	svcRunning, svcDesired, svcPending := fetch(ecsimport.TasksRunning), fetch(ecsimport.TasksDesired), fetch(ecsimport.TasksPending)
	svcUnits, svcBytes, svcInfo := fetch(ecsimport.CPUUnits), fetch(ecsimport.MemoryBytes), fetch(ecsimport.Info)
	clusterTasks := fetch(ecsimport.ClusterTasksRunning)
	taskUse := fetch("task.memory.used_bytes")
	// The agent sends its inventory about every 100 minutes, so look back further for it.
	infos, err := s.series(ctx, "host.info", "", now.Add(-3*time.Hour), now)
	if err != nil {
		s.logger().Error("fleet query", "metric", "host.info", "err", err)
	}
	groups, _ := s.Auth.SourceGroups()
	var retired map[string]store.Retirement
	if s.Retired != nil {
		retired = s.Retired.All()
	}
	gone := []retiredRow{}
	must, err := s.Auth.MustStay()
	if err != nil {
		s.logger().Error("must-stay sources", "err", err)
	}

	var rows []fleetRow
	for _, src := range s.Store.Sources() {
		if x, ok := retired[src.Name]; ok && !must[src.Name] {
			// A computer (a task-mode agent, with a minted token) says goodbye every time its task ends; a
			// load test would fill the list, and the ECS tasks view already shows how each one ended.
			if now.Sub(time.UnixMilli(x.At)) <= RetiredShown && groups[src.Name] != auth.ComputersGroup && s.kindOf(src.Name) != "task" {
				gone = append(gone, retiredRow{Retirement: x, Group: groups[src.Name], LastSeen: src.LastPush})
			}
			continue
		}
		if ecsimport.Leftover(src) {
			continue
		}
		row := fleetRow{Source: src.Name, Group: groups[src.Name], LastSeen: src.LastPush, Kind: "host", MustStay: must[src.Name]}
		if x, ok := retired[src.Name]; ok {
			row.Gone = &x
		}
		switch {
		case s.kindOf(src.Name) != "":
			// Known from an earlier look; a source's kind does not change, and with hundreds of short-lived
			// task sources the look back below must not run for each one every time.
			row.Kind = s.kindOf(src.Name)
		case src.Name == alarm.ProbeSource:
			row.Kind = "probe"
		case len(taskUse[src.Name]) > 0:
			row.Kind = "task"
		case len(svcRunning[src.Name]) > 0 && strings.HasPrefix(src.Name, ecsimport.ServicePrefix):
			row.Kind = "service"
		case len(clusterTasks[src.Name]) > 0 && strings.HasPrefix(src.Name, ecsimport.ClusterPrefix):
			row.Kind = "tasks"
		// A source that pushed in the window without host metrics is an app; only a quiet one needs the
		// longer look back.
		case len(cpu[src.Name]) == 0 && len(total[src.Name]) == 0 &&
			(time.UnixMilli(src.LastPush).After(g.start) || !s.pushedHostMetrics(ctx, src.Name, now)):
			row.Kind = "app"
		}
		switch age := now.Sub(time.UnixMilli(src.LastPush)); {
		case age <= UpWithin:
			row.Status = "up"
		case age <= LateWithin:
			row.Status = "late"
		default:
			row.Status = "down"
		}
		busy, _, _ := cpuPercent(g, cpu[src.Name])
		row.Spark = nullable(busy)
		row.CPU = one(lastNonNaN(busy))
		if t := lastValue(total[src.Name]); t > 0 {
			row.Mem = one(100 * lastValue(used[src.Name]) / t)
		}
		worst := math.NaN()
		for _, sz := range fsSize[src.Name] {
			mount := sz.Labels.Get("mount")
			if BootMount(mount) {
				continue
			}
			for _, u := range fsUsed[src.Name] {
				if u.Labels.Get("mount") == mount && lastValue([]store.Series{sz}) > 0 {
					pct := 100 * lastValue([]store.Series{u}) / lastValue([]store.Series{sz})
					if math.IsNaN(worst) || pct > worst {
						worst, row.DiskAt = pct, mount
					}
				}
			}
		}
		row.Disk = one(worst)
		var net []float64
		for _, sr := range append(slices.Clone(rx[src.Name]), tx[src.Name]...) {
			net = sumInto(net, g.rate(sr.Points))
		}
		row.Net = one(lastNonNaN(net))
		if row.Kind == "service" {
			switch age := now.Sub(time.UnixMilli(src.LastPush)); {
			case age <= ServiceUpWithin:
				row.Status = "up"
			case age <= ServiceLateWithin:
				row.Status = "late"
			default:
				row.Status = "down"
			}
			cpu, _ := g.last(flatten(svcCPU[src.Name]))
			row.Spark = nullable(cpu)
			row.CPU = one(lastValue(svcCPU[src.Name]))
			row.Mem = one(lastValue(svcMem[src.Name]))
			row.Disk, row.Net, row.DiskAt = nil, nil, ""
			si := &serviceInfo{TasksRunning: int(lastValue(svcRunning[src.Name])), TasksDesired: int(lastValue(svcDesired[src.Name])),
				TasksPending: int(lastValue(svcPending[src.Name]))}
			if lb, ok := newestInfo(svcInfo[src.Name]); ok {
				si.Cluster, si.LaunchType, si.TaskDefinition = lb.Get("cluster"), lb.Get("launch_type"), lb.Get("task_definition")
			}
			row.Service = si
			sp := hostSpecs{MemTotal: one(lastValue(svcBytes[src.Name]))}
			if u := lastValue(svcUnits[src.Name]); u > 0 {
				sp.CPUs = one(u / 1024)
			}
			row.Specs = &sp
		}
		if row.Kind == "host" {
			sp := specsFrom(cpuCount[src.Name], total[src.Name], swapTotal[src.Name], fsSize[src.Name], fsUsed[src.Name], infos[src.Name])
			sp.Disks = nil // the fleet shows the total; the host page lists each disk
			row.Specs = &sp
			if row.Status != "down" {
				row.Uptime = uptimeNow(uptime[src.Name], now)
			}
		}
		if row.Gone != nil {
			// It said it was stopping, or its instance is terminated: down now, whatever its last push's age.
			row.Status, row.Uptime = "down", nil
		}
		if row.Kind != "app" || time.UnixMilli(src.LastPush).After(g.start) {
			s.kinds.Store(src.Name, row.Kind)
		}
		if row.Kind == "task" {
			// One ECS task's own agent: the ECS tasks view shows it, joined to the task's record.
			row.CPU, row.Mem, row.Disk, row.Net, row.Spark = nil, nil, nil, nil, nil
		}
		if row.Kind == "tasks" {
			// A cluster's standalone tasks: the ECS tasks view lists them; the fleet only needs the status.
			row.CPU, row.Mem, row.Disk, row.Net, row.Spark = nil, nil, nil, nil, nil
			switch age := now.Sub(time.UnixMilli(src.LastPush)); {
			case age <= ServiceUpWithin:
				row.Status = "up"
			case age <= ServiceLateWithin:
				row.Status = "late"
			default:
				row.Status = "down"
			}
		}
		if row.Kind == "app" || row.Kind == "probe" {
			row.CPU, row.Mem, row.Disk, row.Net, row.Spark = nil, nil, nil, nil, nil
			limit := LatestShown
			if row.Kind == "probe" {
				limit = 0
			}
			row.Latest = s.latest(ctx, g, src.Name, now, limit)
		}
		rows = append(rows, row)
	}
	if t := groupLimited(r); t != nil {
		// A read token kept to groups sees only their sources, and never an ECS task, a cluster's tasks or
		// a service.
		rows = slices.DeleteFunc(rows, func(row fleetRow) bool {
			return !t.MayGroup(row.Group) || row.Kind == "task" || row.Kind == "tasks" || row.Kind == "service"
		})
		gone = slices.DeleteFunc(gone, func(row retiredRow) bool { return !t.MayGroup(row.Group) })
	}
	slices.SortFunc(rows, func(a, b fleetRow) int {
		if c := strings.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		return strings.Compare(a.Source, b.Source)
	})
	slices.SortFunc(gone, func(a, b retiredRow) int { return strings.Compare(a.Source, b.Source) })
	settings, err := s.Auth.GroupSettings()
	if err != nil {
		s.logger().Error("group settings", "err", err)
	}
	if settings == nil {
		settings = map[string]auth.GroupSetting{}
	}
	if t := groupLimited(r); t != nil {
		maps.DeleteFunc(settings, func(g string, _ auth.GroupSetting) bool { return !t.MayGroup(g) })
	}
	agents := map[string]any{"version": ""}
	if rel, err := s.agentRelease(); err == nil {
		agents["version"] = rel.Version
		updating := s.updatesRequested()
		if t := groupLimited(r); t != nil {
			updating = slices.DeleteFunc(updating, func(src string) bool { return !t.MayGroup(groups[src]) })
		}
		agents["updating"] = updating
	}
	writeJSON(w, map[string]any{"now_ms": now.UnixMilli(), "sources": rows, "retired": gone, "groups": settings, "agents": agents})
}

type chart struct {
	Name   string                `json:"name"`
	Unit   string                `json:"unit"`
	Series map[string][]*float64 `json:"series"`
}

// reader gives a host chart its lines from raw samples or from a rollup tier.
type reader interface {
	gauges(metric string) []line
	rates(metric string) []line
}

type rawReader struct {
	s      *Server
	ctx    context.Context
	g      grid
	source string
	from   time.Time
	to     time.Time
}

func (r rawReader) get(metric string) []store.Series {
	m, err := r.s.series(r.ctx, metric, r.source, r.from, r.to)
	if err != nil {
		r.s.logger().Error("host query", "metric", metric, "err", err)
	}
	return m[r.source]
}

func (r rawReader) gauges(metric string) []line {
	var out []line
	for _, sr := range r.get(metric) {
		v, _ := r.g.last(sr.Points)
		out = append(out, line{sr.Labels, v})
	}
	return out
}

func (r rawReader) rates(metric string) []line {
	var out []line
	for _, sr := range r.get(metric) {
		out = append(out, line{sr.Labels, r.g.rate(sr.Points)})
	}
	return out
}

// tierReader averages gauges from each bucket's sum and count, and turns counters' increases into rates.
type tierReader struct {
	s      *Server
	ctx    context.Context
	tier   rollup.Reader
	g      grid
	source string
}

func (r tierReader) agg(metric, name string) map[string]line {
	series, err := r.tier.Query(r.ctx, r.g.start.UnixMilli(), r.g.start.Add(time.Duration(r.g.n)*r.g.step).UnixMilli()-1,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric),
		labels.MustNewMatcher(labels.MatchEqual, "source", r.source),
		labels.MustNewMatcher(labels.MatchEqual, rollup.AggLabel, name))
	if err != nil {
		r.s.logger().Error("tier query", "metric", metric, "err", err)
	}
	out := map[string]line{}
	start, step := r.g.start.UnixMilli(), r.g.step.Milliseconds()
	for _, sr := range series {
		base := labels.NewBuilder(sr.Labels).Del(rollup.AggLabel).Labels()
		v := make([]float64, r.g.n)
		seen := make([]bool, r.g.n)
		for _, p := range sr.Points {
			if i := int((p.T - start) / step); i >= 0 && i < r.g.n {
				v[i] += p.V
				seen[i] = true
			}
		}
		for i := range v {
			if !seen[i] {
				v[i] = math.NaN()
			}
		}
		out[base.String()] = line{base, v}
	}
	return out
}

func (r tierReader) gauges(metric string) []line {
	sums, counts := r.agg(metric, "sum"), r.agg(metric, "count")
	var out []line
	for k, sum := range sums {
		c := counts[k]
		v := make([]float64, r.g.n)
		for i := range v {
			v[i] = math.NaN()
			if c.v != nil && c.v[i] > 0 {
				v[i] = sum.v[i] / c.v[i]
			}
		}
		out = append(out, line{sum.labels, v})
	}
	return out
}

func (r tierReader) rates(metric string) []line {
	var out []line
	secs := r.g.step.Seconds()
	for _, inc := range r.agg(metric, "increase") {
		v := make([]float64, r.g.n)
		for i := range v {
			v[i] = inc.v[i] / secs
		}
		out = append(out, line{inc.labels, v})
	}
	return out
}

func sumLines(n int, lines []line) []float64 {
	var out []float64
	for _, l := range lines {
		out = sumInto(out, l.v)
	}
	if out == nil {
		out = make([]float64, n)
		for i := range out {
			out[i] = math.NaN()
		}
	}
	return out
}

// host answers the host page: aligned chart series for one source over a range.
func (s *Server) host(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	source := r.PathValue("source")
	q := r.URL.Query()
	now := s.now()
	// Either a named range ending now, or start and end (unix seconds, RFC 3339, or a duration before now)
	// for a window anywhere in the past, which is how the dashboard zooms and pans.
	rng, ok := hostRanges[q.Get("range")]
	if !ok {
		rng = time.Hour
	}
	end := now
	if q.Get("start") != "" {
		var err error
		if end, err = parseTime(q.Get("end"), now, now); err != nil {
			http.Error(w, "end: "+err.Error(), http.StatusBadRequest)
			return
		}
		if end.After(now) {
			end = now
		}
		start, err := parseTime(q.Get("start"), end.Add(-time.Hour), now)
		if err != nil {
			http.Error(w, "start: "+err.Error(), http.StatusBadRequest)
			return
		}
		rng = end.Sub(start)
		if rng < time.Minute || rng > 2*365*24*time.Hour {
			http.Error(w, "the window must be between 1 minute and 2 years", http.StatusBadRequest)
			return
		}
	}
	start := end.Add(-rng)
	var rd reader
	var g grid
	tierName := "raw"
	switch {
	// Raw samples are kept only for the raw retention, so an old window reads a rollup even when it is short.
	case rng <= 6*time.Hour && now.Sub(start) <= s.rawRetention():
		step := max(rng/chartPoints, time.Second)
		g = grid{start: start, step: step, n: int(rng / step)}
		// One step before the range, so the first bucket of each counter has a rate.
		rd = rawReader{s: s, ctx: ctx, g: g, source: source, from: g.start.Add(-step), to: end}
	default:
		tier := s.Minute
		tierName = "minute"
		if rng > 30*24*time.Hour || now.Sub(start) > rollup.MinuteRetention {
			tier, tierName = s.Hour, "hour"
		}
		if tier == nil {
			http.Error(w, "no rollup tier for this range", http.StatusNotFound)
			return
		}
		// Buckets are whole tier steps, ending at the window's end or at the last bucket the tier has
		// rolled up, whichever is earlier.
		step := max(rng/chartPoints, tier.Interval()).Truncate(tier.Interval())
		last := end
		if done := time.UnixMilli(tier.Done()); done.Before(last) {
			last = done
		}
		last = last.Truncate(step)
		g = grid{start: last.Add(-rng).Truncate(step), step: step, n: max(int(rng/step), 1)}
		rd = tierReader{s: s, ctx: ctx, tier: tier, g: g, source: source}
	}

	busy, iowait, steal := cpuFromRates(g.n, rd.rates("host.cpu.seconds"))
	charts := []chart{{Name: "CPU", Unit: "%", Series: map[string][]*float64{"busy": nullable(busy), "iowait": nullable(iowait), "steal": nullable(steal)}}}

	load := chart{Name: "Load", Unit: "", Series: map[string][]*float64{}}
	for _, m := range []string{"1", "5", "15"} {
		load.Series[m+" min"] = nullable(sumLines(g.n, rd.gauges("host.load."+m)))
	}
	charts = append(charts, load)

	used, total := sumLines(g.n, rd.gauges("host.mem.used_bytes")), sumLines(g.n, rd.gauges("host.mem.total_bytes"))
	memPct := make([]float64, g.n)
	for i := range memPct {
		memPct[i] = 100 * used[i] / total[i]
	}
	charts = append(charts, chart{Name: "Memory", Unit: "%", Series: map[string][]*float64{"used": nullable(memPct)}},
		chart{Name: "Swap", Unit: "bytes", Series: map[string][]*float64{"used": nullable(sumLines(g.n, rd.gauges("host.mem.swap_used_bytes")))}},
		chart{Name: "Network", Unit: "bytes/s", Series: map[string][]*float64{
			"received": nullable(sumLines(g.n, rd.rates("host.net.rx_bytes"))), "sent": nullable(sumLines(g.n, rd.rates("host.net.tx_bytes")))}},
		chart{Name: "Disk IO", Unit: "bytes/s", Series: map[string][]*float64{
			"read": nullable(sumLines(g.n, rd.rates("host.disk.read_bytes"))), "written": nullable(sumLines(g.n, rd.rates("host.disk.written_bytes")))}})

	fs := chart{Name: "Disk space", Unit: "%", Series: map[string][]*float64{}}
	sizes := rd.gauges("host.fs.size_bytes")
	for _, u := range rd.gauges("host.fs.used_bytes") {
		mount := u.labels.Get("mount")
		for _, sz := range sizes {
			if sz.labels.Get("mount") == mount {
				pct := make([]float64, g.n)
				for i := range pct {
					pct[i] = 100 * u.v[i] / sz.v[i]
				}
				fs.Series[mount] = nullable(pct)
			}
		}
	}
	charts = append(charts, fs)

	var info map[string]string
	invs, _ := s.series(ctx, "host.info", source, now.Add(-72*time.Hour), now)
	if lb, ok := newestInfo(invs[source]); ok {
		info = map[string]string{"kernel": lb.Get("kernel"), "os": lb.Get("os"), "arch": lb.Get("arch"),
			"cpu": lb.Get("cpu"), "instance_type": lb.Get("instance_type")}
	}
	// Specs are the host as it is now, whatever window the charts show.
	recent := func(metric string) []store.Series {
		m, _ := s.series(ctx, metric, source, now.Add(-15*time.Minute), now)
		return m[source]
	}
	specs := specsFrom(recent("host.cpu.count"), recent("host.mem.total_bytes"), recent("host.mem.swap_total_bytes"),
		recent("host.fs.size_bytes"), recent("host.fs.used_bytes"), invs[source])
	writeJSON(w, map[string]any{"source": source, "range_ms": rng.Milliseconds(),
		"start_ms": g.start.UnixMilli(), "end_ms": g.start.Add(time.Duration(g.n) * g.step).UnixMilli(), "step_ms": g.step.Milliseconds(),
		"tier": tierName, "times": g.times(), "charts": charts, "info": info, "specs": specs})
}

func flatten(series []store.Series) []store.Point {
	var out []store.Point
	for _, sr := range series {
		out = append(out, sr.Points...)
	}
	slices.SortFunc(out, func(a, b store.Point) int { return int(a.T - b.T) })
	return out
}

// taskCluster is one cluster's standalone tasks in brief.
type taskCluster struct {
	Name    string `json:"name"`
	Running int    `json:"running"`
	Pending int    `json:"pending"`
	Stopped int    `json:"stopped"`
	Failed  int    `json:"failed"`
}

// ecsTasks lists the standalone ECS tasks the import has seen: ?cluster= one cluster, ?state=running or
// stopped. Each cluster comes with its counts, of all its tasks whatever the filter.
func (s *Server) ecsTasks(w http.ResponseWriter, r *http.Request) {
	if groupLimited(r) != nil {
		http.Error(w, "a read token kept to groups does not read ECS tasks", http.StatusForbidden)
		return
	}
	if s.ECSTasks == nil {
		writeJSON(w, map[string]any{"enabled": false, "clusters": []any{}, "tasks": []any{}})
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state != "" && state != "running" && state != "stopped" {
		http.Error(w, "state must be running or stopped", http.StatusBadRequest)
		return
	}
	all, err := ecsimport.List(r.Context(), s.ECSTasks, q.Get("cluster"), "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	byName := map[string]*taskCluster{}
	var clusters []*taskCluster
	tasks := []ecsimport.Task{}
	for _, t := range all {
		c := byName[t.Cluster]
		if c == nil {
			c = &taskCluster{Name: t.Cluster}
			byName[t.Cluster] = c
			clusters = append(clusters, c)
		}
		switch {
		case t.LastStatus == "RUNNING":
			c.Running++
		case t.LastStatus == "STOPPED":
			c.Stopped++
			if t.Failed {
				c.Failed++
			}
		default:
			c.Pending++
		}
		if state == "" || (state == "stopped") == (t.LastStatus == "STOPPED") {
			tasks = append(tasks, t)
		}
	}
	slices.SortFunc(clusters, func(a, b *taskCluster) int { return strings.Compare(a.Name, b.Name) })
	if clusters == nil {
		clusters = []*taskCluster{}
	}
	writeJSON(w, map[string]any{"enabled": true, "clusters": clusters, "tasks": tasks})
}
