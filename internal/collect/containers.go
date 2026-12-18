package collect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Docker reads container names, states, restart counts and health from the Docker Engine API on its unix
// socket. It only ever issues GET requests: the socket is root-equivalent, and reading is all the agent
// needs.
type Docker struct {
	client *http.Client
}

// errNotGet is what the transport returns for anything but GET, so no code path can change Docker state.
var errNotGet = errors.New("docker: only GET requests are allowed")

type getOnly struct{ next http.RoundTripper }

func (g getOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		return nil, errNotGet
	}
	return g.next.RoundTrip(r)
}

func NewDocker(socket string) *Docker {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns: 2,
	}
	return &Docker{client: &http.Client{Transport: getOnly{tr}}}
}

func (d *Docker) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("docker GET %s: %s", path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(v)
}

// ContainerInfo is what the Docker API says about one container.
type ContainerInfo struct {
	ID       string
	Name     string
	Image    string
	State    string // running, exited, restarting, paused, created, dead
	Restarts int
	Health   string // healthy, unhealthy, starting, or empty without a health check
	// OOMKilled says the kernel killed the container's main process for memory the last time it stopped.
	OOMKilled bool
}

func (d *Docker) Containers(ctx context.Context) ([]ContainerInfo, error) {
	var list []struct {
		ID    string   `json:"Id"`
		Names []string `json:"Names"`
		Image string   `json:"Image"`
		State string   `json:"State"`
	}
	if err := d.get(ctx, "/containers/json?all=1", &list); err != nil {
		return nil, err
	}
	out := make([]ContainerInfo, 0, len(list))
	for _, c := range list {
		info := ContainerInfo{ID: c.ID, Image: c.Image, State: c.State}
		if len(c.Names) > 0 {
			info.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		var detail struct {
			RestartCount int `json:"RestartCount"`
			State        struct {
				OOMKilled bool `json:"OOMKilled"`
				Health    *struct {
					Status string `json:"Status"`
				} `json:"Health"`
			} `json:"State"`
		}
		if err := d.get(ctx, "/containers/"+c.ID+"/json", &detail); err == nil {
			info.Restarts = detail.RestartCount
			info.OOMKilled = detail.State.OOMKilled
			if detail.State.Health != nil {
				info.Health = detail.State.Health.Status
			}
		}
		out = append(out, info)
	}
	return out, nil
}

// Events reads the container event stream until ctx ends, calling changed for each event.
func (d *Docker) Events(ctx context.Context, changed func()) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, `http://docker/events?filters={"type":["container"]}`, nil)
	if err != nil {
		return err
	}
	// The stream stays open, so it must not inherit a client timeout.
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		changed()
	}
	return sc.Err()
}

// CgroupStats is one container's cgroup v2 counters.
type CgroupStats struct {
	CPUSecs  float64
	MemBytes uint64
	MemLimit uint64 // 0 when unlimited
	OOMKills uint64
}

// cgroupDirs are where Docker puts a container's cgroup, under the systemd and the cgroupfs drivers.
func cgroupDirs(root, id string) []string {
	return []string{
		filepath.Join(root, "sys/fs/cgroup/system.slice", "docker-"+id+".scope"),
		filepath.Join(root, "sys/fs/cgroup/docker", id),
	}
}

func readCgroup(dir string) (CgroupStats, error) {
	var st CgroupStats
	cpu, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return st, err
	}
	for line := range bytes.Lines(cpu) {
		if f := strings.Fields(string(line)); len(f) == 2 && f[0] == "usage_usec" {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			st.CPUSecs = float64(n) / 1e6
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "memory.current")); err == nil {
		st.MemBytes, _ = strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
		if v := strings.TrimSpace(string(data)); v != "max" {
			st.MemLimit, _ = strconv.ParseUint(v, 10, 64)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "memory.events")); err == nil {
		for line := range bytes.Lines(data) {
			if f := strings.Fields(string(line)); len(f) == 2 && f[0] == "oom_kill" {
				st.OOMKills, _ = strconv.ParseUint(f[1], 10, 64)
			}
		}
	}
	return st, nil
}

// Containers combines Docker's view, refreshed every Slow call or after an event, with cgroup counters
// read every Fast call.
type Containers struct {
	Root   string
	Docker interface {
		Containers(context.Context) ([]ContainerInfo, error)
	}

	mu    sync.Mutex
	known []ContainerInfo
	dirty atomic.Bool
}

// Changed marks the Docker view stale, so the next Fast call refreshes it. The event stream calls it.
func (c *Containers) Changed() { c.dirty.Store(true) }

func (c *Containers) refresh() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	list, err := c.Docker.Containers(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.known = list
	c.mu.Unlock()
	return nil
}

// Slow refreshes the Docker view and reports state, restarts and health per container.
func (c *Containers) Slow() ([]Sample, error) {
	if err := c.refresh(); err != nil {
		return nil, err
	}
	c.dirty.Store(false)
	return c.state(), nil
}

func (c *Containers) state() []Sample {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Sample
	running := 0
	for _, k := range c.known {
		l := label("container", k.Name)
		up := 0.0
		if k.State == "running" {
			up = 1
			running++
		}
		oom := 0.0
		if k.OOMKilled {
			oom = 1
		}
		out = append(out,
			gauge("container.up", up, l),
			gauge("container.oom_killed", oom, l),
			gauge("container.restarts", float64(k.Restarts), l),
			gauge("container.info", 1, l, label("image", k.Image), label("state", k.State)),
		)
		if k.Health != "" {
			healthy := 0.0
			if k.Health == "healthy" {
				healthy = 1
			}
			out = append(out, gauge("container.healthy", healthy, l))
		}
	}
	out = append(out, gauge("host.containers.running", float64(running)), gauge("host.containers.total", float64(len(c.known))))
	return out
}

// Fast reads each known container's cgroup. After a Docker event it first refreshes the Docker view and
// adds the state samples, so a restart or an OOM kill shows within a second.
func (c *Containers) Fast() ([]Sample, error) {
	var out []Sample
	var errs []error
	if c.dirty.Swap(false) {
		if err := c.refresh(); err != nil {
			errs = append(errs, err)
		} else {
			out = append(out, c.state()...)
		}
	}
	c.mu.Lock()
	known := append([]ContainerInfo(nil), c.known...)
	c.mu.Unlock()
	for _, k := range known {
		if k.State != "running" && k.State != "restarting" && k.State != "paused" {
			continue
		}
		var st CgroupStats
		var err error
		for _, dir := range cgroupDirs(c.Root, k.ID) {
			if st, err = readCgroup(dir); err == nil {
				break
			}
		}
		if err != nil {
			continue // the container stopped between the Docker refresh and now
		}
		l := label("container", k.Name)
		out = append(out,
			counter("container.cpu.seconds", st.CPUSecs, l),
			gauge("container.mem.current_bytes", float64(st.MemBytes), l),
			counter("container.oom_kills", float64(st.OOMKills), l),
		)
		if st.MemLimit > 0 {
			out = append(out, gauge("container.mem.limit_bytes", float64(st.MemLimit), l))
		}
	}
	return out, errors.Join(errs...)
}
