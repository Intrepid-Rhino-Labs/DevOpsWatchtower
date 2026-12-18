package api

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

type containerRow struct {
	Name     string   `json:"name"`
	Image    string   `json:"image"`
	State    string   `json:"state"`
	Up       bool     `json:"up"`
	Restarts *float64 `json:"restarts"`
	Healthy  *float64 `json:"healthy"`
	OOM      bool     `json:"oom_killed"`
	OOMKills *float64 `json:"oom_kills"`
	CPU      *float64 `json:"cpu_pct"` // percent of one core over the last minute
	Mem      *float64 `json:"mem_bytes"`
	Limit    *float64 `json:"mem_limit_bytes"`
}

// containers answers the host page's container table with each container's latest numbers.
func (s *Server) containers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	source := r.PathValue("source")
	now := s.now()
	from := now.Add(-2 * time.Minute)
	get := func(metric string) map[string][]store.Series {
		m, err := s.series(ctx, metric, source, from, now)
		if err != nil {
			s.logger().Error("containers query", "metric", metric, "err", err)
		}
		out := map[string][]store.Series{}
		for _, sr := range m[source] {
			name := sr.Labels.Get("container")
			out[name] = append(out[name], sr)
		}
		return out
	}
	info, up, restarts, healthy := get("container.info"), get("container.up"), get("container.restarts"), get("container.healthy")
	oom, kills, cpu, mem, limit := get("container.oom_killed"), get("container.oom_kills"), get("container.cpu.seconds"), get("container.mem.current_bytes"), get("container.mem.limit_bytes")

	g := grid{start: now.Add(-time.Minute), step: time.Minute, n: 1}
	var rows []containerRow
	for name, inf := range info {
		last := inf[0]
		for _, sr := range inf {
			if n := len(sr.Points); n > 0 && (len(last.Points) == 0 || sr.Points[n-1].T > last.Points[len(last.Points)-1].T) {
				last = sr
			}
		}
		row := containerRow{Name: name, Image: last.Labels.Get("image"), State: last.Labels.Get("state")}
		row.Up = lastValue(up[name]) == 1
		row.OOM = lastValue(oom[name]) == 1
		row.Restarts, row.Healthy = one(lastValue(restarts[name])), one(lastValue(healthy[name]))
		row.OOMKills, row.Mem, row.Limit = one(lastValue(kills[name])), one(lastValue(mem[name])), one(lastValue(limit[name]))
		// The CPU rate is taken over the last minute from the first and last samples in it.
		if pts := flatten(cpu[name]); len(pts) > 1 {
			a, b := pts[0], pts[len(pts)-1]
			if b.V >= a.V && b.T > a.T && b.T >= g.start.UnixMilli() {
				row.CPU = one(100 * (b.V - a.V) / (float64(b.T-a.T) / 1000))
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b containerRow) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, map[string]any{"containers": rows})
}
