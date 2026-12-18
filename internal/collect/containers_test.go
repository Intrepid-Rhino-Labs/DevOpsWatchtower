package collect

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeDocker serves the two Docker API calls the agent makes on a unix socket and records every request.
type fakeDocker struct {
	mu       sync.Mutex
	methods  []string
	restarts int
	oom      bool
}

func (f *fakeDocker) start(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	if len(sock) > 100 {
		sock = filepath.Join(os.TempDir(), "wt-docker-test.sock")
		os.Remove(sock)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.methods = append(f.methods, r.Method)
		restarts, oom := f.restarts, f.oom
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/containers/json":
			json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "aaa", "Names": []string{"/web"}, "Image": "nginx:1.27", "State": "running"},
				{"Id": "bbb", "Names": []string{"/batch"}, "Image": "alpine:3.20", "State": "exited"},
			})
		case strings.HasPrefix(r.URL.Path, "/containers/aaa/json"):
			json.NewEncoder(w).Encode(map[string]any{"RestartCount": restarts, "State": map[string]any{"OOMKilled": false, "Health": map[string]any{"Status": "healthy"}}})
		case strings.HasPrefix(r.URL.Path, "/containers/bbb/json"):
			json.NewEncoder(w).Encode(map[string]any{"RestartCount": 0, "State": map[string]any{"OOMKilled": oom}})
		default:
			http.NotFound(w, r)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func writeCgroup(t *testing.T, root, id, usage, mem, max, oom string) {
	t.Helper()
	dir := filepath.Join(root, "sys/fs/cgroup/system.slice", "docker-"+id+".scope")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec "+usage+"\nuser_usec 1\nsystem_usec 1\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.current"), []byte(mem+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.max"), []byte(max+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.events"), []byte("low 0\nhigh 0\nmax 4\noom 1\noom_kill "+oom+"\n"), 0o644)
}

func TestContainersFromDockerAndCgroups(t *testing.T) {
	f := &fakeDocker{restarts: 2}
	root := t.TempDir()
	writeCgroup(t, root, "aaa", "2500000", "104857600", "536870912", "1")
	c := &Containers{Root: root, Docker: NewDocker(f.start(t))}
	slow, err := c.Slow()
	if err != nil {
		t.Fatal(err)
	}
	if v := valueOf(t, slow, "container.restarts", label("container", "web")); v != 2 {
		t.Errorf("restarts = %v", v)
	}
	if v := valueOf(t, slow, "container.up", label("container", "batch")); v != 0 {
		t.Errorf("exited container up = %v", v)
	}
	if v := valueOf(t, slow, "container.healthy", label("container", "web")); v != 1 {
		t.Errorf("healthy = %v", v)
	}
	if v := valueOf(t, slow, "host.containers.running"); v != 1 {
		t.Errorf("running = %v", v)
	}
	fast, err := c.Fast()
	if err != nil {
		t.Fatal(err)
	}
	if v := valueOf(t, fast, "container.cpu.seconds", label("container", "web")); v != 2.5 {
		t.Errorf("cpu = %v", v)
	}
	if v := valueOf(t, fast, "container.mem.limit_bytes", label("container", "web")); v != 512<<20 {
		t.Errorf("limit = %v", v)
	}
	if v := valueOf(t, fast, "container.oom_kills", label("container", "web")); v != 1 {
		t.Errorf("oom kills = %v", v)
	}
	if got := labelsOf(fast, "container.cpu.seconds", "container"); len(got) != 1 {
		t.Errorf("cgroup read for stopped containers too: %v", got)
	}

	// A restart and an OOM kill, announced by an event, show on the next Fast call.
	f.mu.Lock()
	f.restarts, f.oom = 3, true
	f.mu.Unlock()
	c.Changed()
	fast, _ = c.Fast()
	if v := valueOf(t, fast, "container.restarts", label("container", "web")); v != 3 {
		t.Errorf("restarts after the event = %v", v)
	}
	if v := valueOf(t, fast, "container.oom_killed", label("container", "batch")); v != 1 {
		t.Errorf("oom_killed after the event = %v", v)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.methods {
		if m != http.MethodGet {
			t.Errorf("the agent sent %s to Docker", m)
		}
	}
}

func TestDockerClientRefusesAnythingButGet(t *testing.T) {
	f := &fakeDocker{}
	d := NewDocker(f.start(t))
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://docker/containers/aaa/stop", nil)
	if _, err := d.client.Do(req); !errors.Is(err, errNotGet) {
		t.Errorf("POST through the Docker client: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.methods) != 0 {
		t.Errorf("the socket saw %v", f.methods)
	}
}

func TestUnlimitedMemoryHasNoLimitSeries(t *testing.T) {
	root := t.TempDir()
	writeCgroup(t, root, "aaa", "1", "1", "max", "0")
	st, err := readCgroup(cgroupDirs(root, "aaa")[0])
	if err != nil || st.MemLimit != 0 {
		t.Errorf("stats = %+v, %v", st, err)
	}
}
