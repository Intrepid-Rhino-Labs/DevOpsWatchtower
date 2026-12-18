package ecsimport

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

func taskDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func ecsTask(id, desired, last string, created time.Time, opts ...func(*ecstypes.Task)) ecstypes.Task {
	t := ecstypes.Task{
		TaskArn: aws.String("arn:aws:ecs:us-east-1:1:task/computers/" + id), TaskDefinitionArn: aws.String("arn:aws:ecs:us-east-1:1:task-definition/computer:12"),
		Group: aws.String("family:computer"), LaunchType: ecstypes.LaunchTypeFargate, Cpu: aws.String("1024"), Memory: aws.String("2048"),
		DesiredStatus: aws.String(desired), LastStatus: aws.String(last), CreatedAt: aws.Time(created),
		Tags: []ecstypes.Tag{{Key: aws.String("computer"), Value: aws.String("c-" + id)}},
	}
	for _, o := range opts {
		o(&t)
	}
	return t
}

func stoppedAt(at time.Time, code ecstypes.TaskStopCode, exit int32, reason string) func(*ecstypes.Task) {
	return func(t *ecstypes.Task) {
		t.StartedAt, t.StoppedAt, t.StopCode, t.StoppedReason = aws.Time(at.Add(-time.Minute)), aws.Time(at), code, aws.String(reason)
		t.Containers = []ecstypes.Container{{Name: aws.String("computer"), ExitCode: aws.Int32(exit)}}
	}
}

func TestImportTracksStandaloneTasks(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	db, st := taskDB(t), &fakeStore{}
	ecsAPI := &fakeECS{tasks: map[string][]ecstypes.Task{"computers": {
		ecsTask("run1", "RUNNING", "RUNNING", now.Add(-10*time.Minute), func(t *ecstypes.Task) { t.StartedAt = aws.Time(now.Add(-9 * time.Minute)) }),
		ecsTask("prov", "RUNNING", "PROVISIONING", now.Add(-7*time.Minute)),
		ecsTask("bad", "STOPPED", "STOPPED", now.Add(-20*time.Minute), stoppedAt(now.Add(-5*time.Minute), ecstypes.TaskStopCodeEssentialContainerExited, 1, "Essential container in task exited")),
		ecsTask("asked", "STOPPED", "STOPPED", now.Add(-30*time.Minute), stoppedAt(now.Add(-3*time.Minute), ecstypes.TaskStopCodeUserInitiated, 137, "Task stopped by user")),
		ecsTask("svc", "RUNNING", "RUNNING", now.Add(-time.Hour), func(t *ecstypes.Task) { t.Group = aws.String("service:web") }),
	}}}
	im := &Importer{Store: st, DB: db, ECS: ecsAPI, CloudWatch: &fakeCW{}, Now: func() time.Time { return now },
		Config: alarm.ECSImport{Clusters: []string{"none"}, Tasks: []string{"computers"}, KeepStopped: alarm.Duration(time.Hour)}}
	if err := im.pollTasks(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	all, err := List(context.Background(), db, "computers", "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Task{}
	for _, task := range all {
		byID[task.ID] = task
	}
	if len(all) != 4 || byID["svc"].ID != "" {
		t.Fatalf("tasks = %d %v, want the four standalone ones, not the service's", len(all), byID)
	}
	run := byID["run1"]
	if run.Family != "computer:12" || run.LaunchType != "fargate" || *run.CPUUnits != 1024 || *run.MemoryMiB != 2048 || run.Tags["computer"] != "c-run1" || run.StartedMs == nil {
		t.Errorf("running task = %+v", run)
	}
	if !byID["bad"].Failed || *byID["bad"].ExitCode != 1 || byID["bad"].StoppedReason != "Essential container in task exited" {
		t.Errorf("bad = %+v, want failed with exit 1", byID["bad"])
	}
	if byID["asked"].Failed {
		t.Errorf("a task stopped on request with exit 137 counted as failed")
	}
	if r, _ := List(context.Background(), db, "computers", "running"); len(r) != 2 {
		t.Errorf("running = %d, want run1 and prov", len(r))
	}
	counts := map[string]float64{}
	for _, req := range st.reqs {
		if req.Source == "ecs:computers" && req.Stream == TasksStream {
			for _, s := range req.Batches[0].Series {
				counts[s.Metric] = s.Values[0]
			}
		}
	}
	want := map[string]float64{ClusterTasksRunning: 1, ClusterTasksPending: 1, ClusterOldestPending: 420, ClusterTasksStartedHour: 3,
		ClusterTasksStoppedHour: 2, ClusterTasksFailedHour: 1}
	for m, v := range want {
		if counts[m] != v {
			t.Errorf("%s = %v, want %v (all %v)", m, counts[m], v, counts)
		}
	}

	// Two hours on: run1 has vanished from ECS's lists, and everything stopped is past keep_stopped.
	later := now.Add(2 * time.Hour)
	ecsAPI.tasks["computers"] = nil
	if err := im.pollTasks(context.Background(), later); err != nil {
		t.Fatal(err)
	}
	left, _ := List(context.Background(), db, "computers", "")
	gone := map[string]Task{}
	for _, task := range left {
		gone[task.ID] = task
	}
	if g := gone["run1"]; g.LastStatus != "STOPPED" || g.StoppedReason != goneReason || g.StoppedMs == nil {
		t.Errorf("vanished task = %+v, want stopped as no longer listed", g)
	}
	if _, ok := gone["bad"]; ok {
		t.Errorf("a task stopped 2 h 5 min ago outlived keep_stopped of 1 h: %v", gone)
	}
}

func TestImportTasksInEveryCluster(t *testing.T) {
	now := time.Now()
	db, st := taskDB(t), &fakeStore{}
	ecsAPI := &fakeECS{tasks: map[string][]ecstypes.Task{"lab": {ecsTask("x", "RUNNING", "RUNNING", now)}}}
	im := &Importer{Store: st, DB: db, ECS: ecsAPI, CloudWatch: &fakeCW{}, Config: alarm.ECSImport{Tasks: []string{"*"}}, Now: func() time.Time { return now }}
	if err := im.pollTasks(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if all, _ := List(context.Background(), db, "", ""); len(all) != 1 || all[0].Cluster != "lab" {
		t.Errorf("tasks = %+v, want lab's one task found through ListClusters", all)
	}
}

func TestFailed(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		code string
		exit *int64
		want bool
	}{
		{"TaskFailedToStart", nil, true},
		{"EssentialContainerExited", i(1), true},
		{"EssentialContainerExited", i(0), false},
		{"UserInitiated", i(137), false},
		{"ServiceSchedulerInitiated", i(143), false},
		{"SpotInterruption", i(137), false},
		{"Unknown", nil, false},
		{"", i(1), false},
	} {
		if got := Failed(c.code, c.exit); got != c.want {
			t.Errorf("Failed(%q, %v) = %v, want %v", c.code, c.exit, got, c.want)
		}
	}
}

// fakeSeries answers the join's queries with fixed task-mode series.
type fakeSeries struct{ cpu, mem []float64 }

func (f *fakeSeries) Query(_ context.Context, mint, maxt int64, ms ...*labels.Matcher) ([]store.Series, error) {
	vals := f.cpu
	if ms[0].Value == "task.memory.used_bytes" {
		vals = f.mem
	}
	sr := store.Series{Labels: labels.FromStrings(store.NameLabel, ms[0].Value, "source", "computer-run1", "task_id", "run1")}
	for i, v := range vals {
		sr.Points = append(sr.Points, store.Point{T: maxt - int64(len(vals)-i)*10_000, V: v})
	}
	return []store.Series{sr}, nil
}

func TestImportJoinsTaskModeUse(t *testing.T) {
	now := time.Now()
	db := taskDB(t)
	use := &fakeSeries{cpu: []float64{40, 70, 55}, mem: []float64{3e8, 5e8}}
	im := &Importer{Store: &fakeStore{}, DB: db, Series: use, CloudWatch: &fakeCW{},
		ECS:    &fakeECS{tasks: map[string][]ecstypes.Task{"computers": {ecsTask("run1", "RUNNING", "RUNNING", now.Add(-time.Hour))}}},
		Config: alarm.ECSImport{Tasks: []string{"computers"}}, Now: func() time.Time { return now }}
	get := func() Task {
		t.Helper()
		if err := im.pollTasks(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		all, _ := List(context.Background(), db, "computers", "")
		if len(all) != 1 {
			t.Fatalf("tasks = %v", all)
		}
		return all[0]
	}
	got := get()
	if got.Source != "computer-run1" || *got.CPUPct != 55 || *got.PeakCPUPct != 70 || *got.MemBytes != 5e8 || *got.PeakMemBytes != 5e8 {
		t.Errorf("joined = source %q cpu %v peak %v mem %v peak %v", got.Source, *got.CPUPct, *got.PeakCPUPct, *got.MemBytes, *got.PeakMemBytes)
	}
	// Quieter now: the latest follows, the peak stays.
	use.cpu, use.mem = []float64{10, 12}, []float64{2e8}
	now = now.Add(5 * time.Minute)
	got = get()
	if *got.CPUPct != 12 || *got.PeakCPUPct != 70 || *got.MemBytes != 2e8 || *got.PeakMemBytes != 5e8 {
		t.Errorf("after = cpu %v peak %v mem %v peak %v, want the peaks kept", *got.CPUPct, *got.PeakCPUPct, *got.MemBytes, *got.PeakMemBytes)
	}
}

func TestLeftoverSources(t *testing.T) {
	for src, want := range map[store.Source]bool{
		{Name: "api", Stream: Stream}:                           true,
		{Name: ServiceSource("api"), Stream: Stream}:            false,
		{Name: "computers", Stream: TasksStream}:                true,
		{Name: ClusterSource("computers"), Stream: TasksStream}: false,
		{Name: "api", Stream: "agent-1"}:                        false,
	} {
		if got := Leftover(src); got != want {
			t.Errorf("Leftover(%+v) = %v, want %v", src, got, want)
		}
	}
}
