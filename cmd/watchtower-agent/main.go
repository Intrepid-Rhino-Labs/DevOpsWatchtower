// Command watchtower-agent collects host metrics and pushes them to a watchtower collector.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/agent"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/agentupdate"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/power"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "update" {
		if err := update(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower-agent update:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "enroll" {
		if err := enroll(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower-agent enroll:", err)
			os.Exit(1)
		}
		return
	}
	// A Mac has no EC2 metadata and seldom a Docker socket at the Linux path, and it is often a laptop on
	// battery: collect every 10 s there unless --interval says otherwise.
	mac := runtime.GOOS == "darwin"
	defaultDocker, defaultIMDS := "/var/run/docker.sock", agent.IMDS
	if mac {
		defaultDocker, defaultIMDS = "", ""
	}
	showVersion := flag.Bool("version", false, "print the version and exit")
	printOnce := flag.Bool("print", false, "collect twice, one interval apart, print what was read and exit")
	interval := flag.Duration("interval", time.Second, "time between collections (in host mode on macOS and in task mode, 10 s unless set)")
	collector := flag.String("collector", "", "collector base URL, such as https://watchtower.example.com; runs the agent")
	source := flag.String("source", "", "this host's name at the collector (default: the hostname)")
	bufferDir := flag.String("buffer-dir", "/var/lib/watchtower/buffer", "directory for batches not yet acked")
	bufferBytes := flag.Int64("buffer-bytes", 64<<20, "buffer size cap; past it the oldest batches are dropped")
	bufferAge := flag.Duration("buffer-age", 24*time.Hour, "buffer age cap; older batches are dropped")
	tokenFile := flag.String("token-file", defaultTokenFile, "file holding this source's push token, from enroll; WATCHTOWER_TOKEN is used when the file is missing")
	dockerSocket := flag.String("docker-socket", defaultDocker, "Docker Engine socket, read with GET only; empty to skip containers")
	imds := flag.String("imds", defaultIMDS, "EC2 instance metadata URL, polled every 5 s for a spot interruption notice; empty to skip")
	mode := flag.String("mode", "host", "host: watch this machine; task: watch the ECS task this runs in, from its task metadata endpoint")
	metadataURI := flag.String("metadata", os.Getenv("ECS_CONTAINER_METADATA_URI_V4"), "task mode: the ECS task metadata endpoint (version 4)")
	updateRequest := flag.String("update-request", "", "host mode: file to write when the collector asks this agent to update, which the root-owned updater watches; empty never asks")
	nameFile := flag.String("name-file", agent.DefaultNameFile, "host mode: file holding a name to show for this server beside its source, read every minute (1 to 40 letters, digits, spaces, dots, underscores and hyphens, starting and ending with a letter or digit); a missing or empty file is no name, and an empty path never reports one")
	var labels labelFlags
	flag.Var(&labels, "label", "task mode: key=value put on task.info, such as computer=c-42; repeatable")
	flag.Parse()
	intervalSet := false
	flag.Visit(func(f *flag.Flag) { intervalSet = intervalSet || f.Name == "interval" })

	switch {
	case *showVersion:
		fmt.Println(version)
	case *printOnce:
		if err := printHost(*interval); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower-agent:", err)
			os.Exit(1)
		}
	case *collector != "" && *mode == "task":
		every := *interval
		if !intervalSet {
			every = 10 * time.Second
		}
		if err := runTaskAgent(*collector, *source, *bufferDir, *tokenFile, *metadataURI, labels, *bufferBytes, *bufferAge, every); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower-agent:", err)
			os.Exit(1)
		}
	case *collector != "" && *mode != "host":
		fmt.Fprintln(os.Stderr, "watchtower-agent: --mode must be host or task")
		os.Exit(2)
	case *collector != "":
		every, onBattery := *interval, time.Duration(0)
		if mac && !intervalSet {
			// Under UpWithin (30 s), so a Mac on battery still shows up between pushes.
			every, onBattery = 10*time.Second, 20*time.Second
		}
		if err := runAgent(*collector, *source, *bufferDir, *tokenFile, *dockerSocket, *imds, *updateRequest, *nameFile, *bufferBytes, *bufferAge, every, onBattery); err != nil {
			fmt.Fprintln(os.Stderr, "watchtower-agent:", err)
			os.Exit(1)
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}

const defaultTokenFile = "/var/lib/watchtower/token"

// enroll trades an enrollment code or a group key for this host's push token and writes it, readable by
// the agent's user only.
func enroll(args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	collector := fs.String("collector", "", "collector base URL")
	code := fs.String("code", "", "one-time enrollment code from the dashboard")
	groupKey := fs.String("group-key", "", "group enrollment key; read from WATCHTOWER_GROUP_KEY when unset")
	source := fs.String("source", "", "this host's name at the collector (default: the hostname)")
	tokenFile := fs.String("token-file", defaultTokenFile, "where to write the token")
	fs.Parse(args)
	if *groupKey == "" {
		*groupKey = os.Getenv("WATCHTOWER_GROUP_KEY")
	}
	if *collector == "" || (*code == "") == (*groupKey == "") {
		return errors.New("need --collector and one of --code or --group-key")
	}
	if *source == "" {
		h, err := os.Hostname()
		if err != nil {
			return err
		}
		*source = strings.ToLower(h)
	}
	token, err := push.Enroll(context.Background(), *collector, *code, *groupKey, *source)
	if err != nil {
		return err
	}
	tmp := *tokenFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, *tokenFile); err != nil {
		return err
	}
	fmt.Println("enrolled as", *source)
	return nil
}

func runAgent(collector, source, bufferDir, tokenFile, dockerSocket, imds, updateRequest, nameFile string, bufferBytes int64, bufferAge, interval, batteryInterval time.Duration) error {
	if !collect.Supported {
		return fmt.Errorf("collection is linux and macOS only; this build is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if source == "" {
		h, err := os.Hostname()
		if err != nil {
			return err
		}
		source = strings.ToLower(h)
	}
	token, err := pushToken(tokenFile, os.Getenv)
	if err != nil {
		return err
	}
	client := push.NewClient(collector)
	client.Token = token
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	opts := buffer.DefaultOptions()
	opts.MaxBytes, opts.MaxAge = bufferBytes, bufferAge
	// A laptop's disk need not wake for every batch: one is lost only if the Mac crashes within a second
	// of writing it.
	opts.Sync = runtime.GOOS != "darwin"
	buf, err := buffer.Open(bufferDir, opts)
	if err != nil {
		return err
	}
	defer buf.Close()
	for _, d := range buf.Damaged() {
		logger.Warn("the buffer was damaged", "segment", d)
	}
	a := &agent.Agent{
		Host: collect.NewHost(), Buffer: buf, Interval: interval, BatteryInterval: batteryInterval, SlowEvery: 10, Logger: logger,
		Sender: &agent.Sender{Buffer: buf, Pusher: client, Source: source, Logger: logger},
	}
	if nameFile != "" {
		a.Name = &agent.NameFile{Path: nameFile, Logger: logger}
	}
	if runtime.GOOS == "darwin" {
		// launchd has no memory cap; past this the agent exits and launchd starts it again, as systemd's
		// MemoryMax does on Linux.
		a.MaxRSS = 256 << 20
	}
	if imds != "" {
		a.Spot = &agent.Spot{URL: imds}
		// The instance type and id go on host.info; off EC2 there are none, and that is fine.
		tctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if t, err := agent.InstanceType(tctx, imds, nil); err == nil {
			a.Host.InventoryLabels = append(a.Host.InventoryLabels, collect.Label{Name: "instance_type", Value: t})
		}
		if id, err := agent.InstanceID(tctx, imds, nil); err == nil {
			a.Host.InventoryLabels = append(a.Host.InventoryLabels, collect.Label{Name: "instance_id", Value: id})
		}
		cancel()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if _, err := os.Stat(dockerSocket); dockerSocket != "" && err == nil {
		d := collect.NewDocker(dockerSocket)
		a.Containers = &collect.Containers{Root: "/", Docker: d}
		go func() {
			for ctx.Err() == nil {
				err := d.Events(ctx, a.Containers.Changed)
				if ctx.Err() == nil {
					logger.Warn("docker events", "err", err)
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Second):
					}
				}
			}
		}()
	}
	a.Host.InventoryLabels = append(a.Host.InventoryLabels, collect.Label{Name: "agent_version", Value: version})
	if updateRequest != "" {
		go agentupdate.Poll(ctx, http.DefaultClient, collector, token, version, updateRequest, 10*time.Minute, logger.Info)
	}
	if power.Supported {
		go func() {
			if err := power.Watch(ctx, power.Handler{Sleep: a.Sleep, Wake: a.Wake}); err != nil {
				logger.Warn("sleep notifications", "err", err)
			}
		}()
	}
	logger.Info("watchtower-agent running", "collector", collector, "source", source, "stream", buf.Stream(), "version", version)
	return a.Run(ctx)
}

func printHost(interval time.Duration) error {
	if !collect.Supported {
		return fmt.Errorf("collection is linux and macOS only; this build is %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	h := collect.NewHost()
	inventory := h.Inventory()
	first, err := h.Fast()
	if err != nil {
		return err
	}
	prev := collect.Snapshot{At: time.Now(), Samples: first}
	if _, err := h.Slow(); err != nil {
		fmt.Fprintln(os.Stderr, "watchtower-agent:", err)
	}
	time.Sleep(interval)
	second, err := h.Fast()
	if err != nil {
		return err
	}
	cur := collect.Snapshot{At: time.Now(), Samples: second}
	slow, err := h.Slow()
	if err != nil {
		fmt.Fprintln(os.Stderr, "watchtower-agent:", err)
	}
	collect.Print(os.Stdout, prev, cur, slow, inventory)
	return nil
}

// pushToken is the token the agent pushes with: the enrolled token file, or, where there is none, the
// WATCHTOWER_TOKEN environment variable, as a Fargate task gets a token its scheduler minted for it.
func pushToken(tokenFile string, getenv func(string) string) (string, error) {
	data, err := os.ReadFile(tokenFile)
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if t := strings.TrimSpace(getenv("WATCHTOWER_TOKEN")); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("no push token: run watchtower-agent enroll, or set WATCHTOWER_TOKEN")
}

// labelFlags collects repeated --label key=value flags.
type labelFlags []collect.Label

func (l *labelFlags) String() string { return fmt.Sprint(*l) }

func (l *labelFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" || strings.HasPrefix(k, "__") {
		return fmt.Errorf("want key=value, got %q", v)
	}
	*l = append(*l, collect.Label{Name: k, Value: val})
	return nil
}

// runTaskAgent watches the ECS task it runs in. The push token comes only from the token file, never the
// environment or the command line, so a process that may not read that file can't learn it.
func runTaskAgent(collector, source, bufferDir, tokenFile, metadataURI string, labels labelFlags, bufferBytes int64, bufferAge, interval time.Duration) error {
	if source == "" {
		return errors.New("task mode needs --source, such as computer-<id>")
	}
	if metadataURI == "" {
		return errors.New("task mode needs ECS_CONTAINER_METADATA_URI_V4 (set by ECS in every container) or --metadata")
	}
	token, err := pushToken(tokenFile, func(string) string { return "" })
	if err != nil {
		return fmt.Errorf("task mode reads its token from --token-file only: %w", err)
	}
	client := push.NewClient(collector)
	client.Token = token
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	opts := buffer.DefaultOptions()
	opts.MaxBytes, opts.MaxAge = bufferBytes, bufferAge
	buf, err := buffer.Open(bufferDir, opts)
	if err != nil {
		return err
	}
	defer buf.Close()
	for _, d := range buf.Damaged() {
		logger.Warn("the buffer was damaged", "segment", d)
	}
	a := &agent.Agent{
		Host: collect.NewHost(), Buffer: buf, Interval: interval, SlowEvery: 10, Logger: logger,
		Sender: &agent.Sender{Buffer: buf, Pusher: client, Source: source, Logger: logger},
		Task:   &collect.TaskStats{URI: metadataURI, Labels: labels},
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger.Info("watchtower-agent running in task mode", "collector", collector, "source", source, "stream", buf.Stream(), "version", version)
	return a.Run(ctx)
}

// update moves this agent to the release its collector offers, when that is newer: it runs as root, from
// watchtower-agent-update.service, which the request file the agent writes starts. It takes the agent's own
// flags (from agent.env) and ignores those it does not use. The request file goes whatever happens, so a
// failure does not loop; the agent asks again within 10 minutes if the update is still wanted.
func update(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	collector := fs.String("collector", "", "collector base URL")
	request := fs.String("update-request", "", "the request file to remove")
	force := fs.Bool("force", false, "install the offered release even if it is not newer")
	restart := fs.String("restart", defaultRestart(), "service to restart after installing: a systemd unit, or on macOS a launchd service target; empty restarts nothing")
	fs.String("source", "", "ignored")
	fs.String("token-file", "", "ignored")
	fs.String("buffer-dir", "", "ignored")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *request != "" {
		// launchd's WatchPaths starts the updater again when the request file is removed; with no
		// request there is nothing to do.
		if _, err := os.Stat(*request); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		defer os.Remove(*request)
	}
	if *collector == "" {
		return errors.New("--collector is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Minute}
	rel, err := agentupdate.Fetch(ctx, client, *collector, "", version)
	if err != nil {
		return err
	}
	if !*force && !agentupdate.Newer(rel.Version, version) {
		fmt.Printf("already at %s (the collector offers %s)\n", version, rel.Version)
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	runVersion := func(path string) (string, error) {
		out, err := exec.CommandContext(ctx, path, "--version").Output()
		return string(out), err
	}
	if err := agentupdate.Install(ctx, client, *collector, rel, runtime.GOOS+"_"+runtime.GOARCH, self, runVersion); err != nil {
		return err
	}
	fmt.Printf("updated %s to %s\n", version, rel.Version)
	if *restart == "" {
		return nil
	}
	if runtime.GOOS == "darwin" {
		return exec.CommandContext(ctx, "launchctl", "kickstart", "-k", *restart).Run()
	}
	return exec.CommandContext(ctx, "systemctl", "restart", *restart).Run()
}

// LaunchdLabel is the Mac agent's launchd job; its updater is LaunchdLabel + "-update".
const LaunchdLabel = "dev.watchtower.agent"

func defaultRestart() string {
	if runtime.GOOS == "darwin" {
		return "system/" + LaunchdLabel
	}
	return "watchtower-agent.service"
}
