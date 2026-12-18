package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// TaskStats reads an ECS task's own use from the task metadata endpoint (version 4), for an agent running
// inside a Fargate task, where there is no host to read: the task's size and identity from /task, and each
// container's CPU, memory and network counters (Docker stats) from /task/stats. Every series carries the
// task's id, so the collector can join them to the ECS import's record of the task.
type TaskStats struct {
	// URI is the metadata endpoint, ECS_CONTAINER_METADATA_URI_V4 in the task's environment.
	URI  string
	HTTP *http.Client
	// Labels go on task.info, such as a computer's id.
	Labels []Label
	Now    func() time.Time

	meta    *taskMeta
	prevCPU float64
	prevAt  time.Time
}

type taskMeta struct {
	Cluster          string `json:"Cluster"`
	TaskARN          string `json:"TaskARN"`
	Family           string `json:"Family"`
	Revision         string `json:"Revision"`
	LaunchType       string `json:"LaunchType"`
	AvailabilityZone string `json:"AvailabilityZone"`
	Limits           struct {
		CPU    float64 `json:"CPU"`    // vCPUs
		Memory float64 `json:"Memory"` // MiB
	} `json:"Limits"`
	Containers []struct {
		DockerID string `json:"DockerId"`
		Name     string `json:"Name"`
	} `json:"Containers"`
}

type dockerStats struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage float64 `json:"total_usage"` // nanoseconds
		} `json:"cpu_usage"`
		OnlineCPUs float64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage float64            `json:"usage"`
		Limit float64            `json:"limit"`
		Stats map[string]float64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes float64 `json:"rx_bytes"`
		TxBytes float64 `json:"tx_bytes"`
	} `json:"networks"`
}

func (t *TaskStats) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *TaskStats) get(ctx context.Context, path string, v any) error {
	client := t.HTTP
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(t.URI, "/")+path, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("task metadata %s: %s", path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(v)
}

// TaskID is the task's id from its ARN, once the metadata has been read.
func (t *TaskStats) TaskID() string {
	if t.meta == nil {
		return ""
	}
	return t.meta.TaskARN[strings.LastIndex(t.meta.TaskARN, "/")+1:]
}

// Collect reads the task's use once: per container, CPU seconds and memory in use; for the task, CPU
// utilization of its vCPU limit since the last read, memory in use and its limit, and network counters;
// and task.info with the task's identity and Labels.
func (t *TaskStats) Collect(ctx context.Context) ([]Sample, error) {
	if t.meta == nil {
		var m taskMeta
		if err := t.get(ctx, "/task", &m); err != nil {
			return nil, err
		}
		t.meta = &m
	}
	stats := map[string]*dockerStats{}
	if err := t.get(ctx, "/task/stats", &stats); err != nil {
		return nil, err
	}
	at := t.now()
	m := t.meta
	id := label("task_id", t.TaskID())
	var out []Sample
	var cpu, mem, memLimit, rx, tx float64
	online := 0.0
	for _, c := range m.Containers {
		s := stats[c.DockerID]
		if s == nil {
			continue // a container that has stopped or not started
		}
		name := label("container", c.Name)
		secs := s.CPUStats.CPUUsage.TotalUsage / 1e9
		// In use is usage less the page cache the kernel can take back, as ECS reports it: inactive_file on
		// cgroup v2, cache on v1.
		used := s.MemoryStats.Usage
		if v, ok := s.MemoryStats.Stats["inactive_file"]; ok {
			used -= v
		} else if v, ok := s.MemoryStats.Stats["cache"]; ok {
			used -= v
		}
		used = max(used, 0)
		out = append(out, counter("container.cpu.seconds", secs, name, id), gauge("container.mem.bytes", used, name, id))
		cpu += secs
		mem += used
		memLimit += s.MemoryStats.Limit
		online = max(online, s.CPUStats.OnlineCPUs)
		// Containers in one awsvpc task share its network interface, so each sees the same counters; take
		// the largest rather than adding them up.
		var rxc, txc float64
		for _, n := range s.Networks {
			rxc += n.RxBytes
			txc += n.TxBytes
		}
		rx, tx = max(rx, rxc), max(tx, txc)
	}
	limitCPU := m.Limits.CPU
	if limitCPU <= 0 {
		limitCPU = online
	}
	if m.Limits.Memory > 0 {
		memLimit = m.Limits.Memory * 1024 * 1024
	}
	out = append(out,
		counter("task.cpu.seconds", cpu, id),
		gauge("task.memory.used_bytes", mem, id),
		counter("task.net.rx_bytes", rx, id),
		counter("task.net.tx_bytes", tx, id),
	)
	if memLimit > 0 {
		out = append(out, gauge("task.memory.limit_bytes", memLimit, id))
	}
	if limitCPU > 0 {
		out = append(out, gauge("task.cpu.limit_vcpus", limitCPU, id))
		if !t.prevAt.IsZero() && cpu >= t.prevCPU {
			if dt := at.Sub(t.prevAt).Seconds(); dt > 0 {
				out = append(out, gauge("task.cpu.utilization", 100*(cpu-t.prevCPU)/dt/limitCPU, id))
			}
		}
	}
	t.prevCPU, t.prevAt = cpu, at
	cluster := m.Cluster[strings.LastIndex(m.Cluster, "/")+1:]
	info := []Label{id, label("cluster", cluster), label("family", m.Family+":"+m.Revision),
		label("launch_type", strings.ToLower(m.LaunchType)), label("availability_zone", m.AvailabilityZone)}
	out = append(out, gauge("task.info", 1, append(info, t.Labels...)...))
	return out, nil
}
