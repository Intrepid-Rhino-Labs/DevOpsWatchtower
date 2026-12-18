package ecsimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Per-cluster numbers about standalone tasks, written under the cluster's name as a source, so ordinary
// threshold rules can alarm on them (a task stuck pending, tasks failing).
const (
	ClusterTasksRunning           = "ecs.tasks.running"
	ClusterTasksPending           = "ecs.tasks.pending"
	ClusterOldestPending          = "ecs.tasks.oldest_pending_seconds"
	ClusterTasksStartedHour       = "ecs.tasks.started_last_hour"
	ClusterTasksStoppedHour       = "ecs.tasks.stopped_last_hour"
	ClusterTasksFailedHour        = "ecs.tasks.failed_last_hour"
	TasksStream                   = "ecs-tasks"
	goneReason                    = "no longer listed by ECS"
	describeTasksPerCall          = 100
	listTasksPerCall        int32 = 100
)

// Task is one standalone ECS task as the import last saw it.
type Task struct {
	ARN           string            `json:"arn"`
	Cluster       string            `json:"cluster"`
	ID            string            `json:"id"`
	Family        string            `json:"family"`
	LaunchType    string            `json:"launch_type"`
	CPUUnits      *float64          `json:"cpu_units"`
	MemoryMiB     *float64          `json:"memory_mib"`
	CreatedMs     *int64            `json:"created_ms"`
	StartedMs     *int64            `json:"started_ms"`
	StoppedMs     *int64            `json:"stopped_ms"`
	LastStatus    string            `json:"last_status"`
	DesiredStatus string            `json:"desired_status"`
	StopCode      string            `json:"stop_code,omitempty"`
	StoppedReason string            `json:"stopped_reason,omitempty"`
	ExitCode      *int64            `json:"exit_code"`
	Failed        bool              `json:"failed"`
	Tags          map[string]string `json:"tags"`
	UpdatedMs     int64             `json:"updated_ms"`
	// From the task-mode agent inside the task, when it runs one: its source, its latest CPU (percent of
	// the task's vCPUs) and memory in use, and the highest of each seen.
	Source       string   `json:"source,omitempty"`
	CPUPct       *float64 `json:"cpu_pct"`
	MemBytes     *float64 `json:"mem_bytes"`
	PeakCPUPct   *float64 `json:"peak_cpu_pct"`
	PeakMemBytes *float64 `json:"peak_mem_bytes"`
}

// pending are the statuses before a task runs.
var pending = []string{"PROVISIONING", "PENDING", "ACTIVATING"}

// Failed says whether a stopped task ended badly: it failed to start, or a container exited non-zero
// when nobody asked it to stop. A task stopped on request (StopTask, a scale-in) or by a Fargate Spot
// interruption usually exits 137 or 143, and that is not a failure.
func Failed(stopCode string, exitCode *int64) bool {
	switch stopCode {
	case string(ecstypes.TaskStopCodeTaskFailedToStart):
		return true
	case string(ecstypes.TaskStopCodeUserInitiated), string(ecstypes.TaskStopCodeServiceSchedulerInitiated),
		string(ecstypes.TaskStopCodeSpotInterruption), string(ecstypes.TaskStopCodeTerminationNotice), "":
		return false
	}
	return exitCode != nil && *exitCode != 0
}

// pollTasks reads the standalone tasks of the configured clusters, records them, marks running ones ECS
// no longer lists as stopped, forgets those stopped longer ago than KeepStopped, and writes each cluster's
// counts.
func (im *Importer) pollTasks(ctx context.Context, now time.Time) error {
	clusters := slices.Clone(im.Config.Tasks)
	if slices.Contains(clusters, "*") {
		var err error
		if clusters, err = im.listClusters(ctx); err != nil {
			return err
		}
	}
	slices.Sort(clusters)
	var errs error
	for _, cluster := range clusters {
		if err := im.clusterTasks(ctx, cluster, now); err != nil {
			errs = joinErr(errs, fmt.Errorf("cluster %s tasks: %w", cluster, err))
		}
	}
	keep := time.Duration(im.Config.KeepStopped)
	if keep <= 0 {
		keep = alarm.DefaultKeepStopped
	}
	if im.Series != nil {
		if err := im.joinTaskUse(ctx, now); err != nil {
			errs = joinErr(errs, fmt.Errorf("task use: %w", err))
		}
	}
	cutoff := now.Add(-keep).UnixMilli()
	if _, err := im.DB.ExecContext(ctx, `DELETE FROM ecs_tasks WHERE (stopped IS NOT NULL AND stopped < ?) OR updated < ?`, cutoff, cutoff); err != nil {
		errs = joinErr(errs, err)
	}
	return errs
}

func (im *Importer) clusterTasks(ctx context.Context, cluster string, now time.Time) error {
	var arns []string
	for _, status := range []ecstypes.DesiredStatus{ecstypes.DesiredStatusRunning, ecstypes.DesiredStatusStopped} {
		var token *string
		for {
			out, err := im.ECS.ListTasks(ctx, &ecs.ListTasksInput{Cluster: aws.String(cluster), DesiredStatus: status, NextToken: token, MaxResults: aws.Int32(listTasksPerCall)})
			if err != nil {
				return fmt.Errorf("list tasks: %w", err)
			}
			arns = append(arns, out.TaskArns...)
			if token = out.NextToken; token == nil {
				break
			}
		}
	}
	slices.Sort(arns)
	arns = slices.Compact(arns)
	at := now.UnixMilli()
	seen := map[string]bool{}
	var current []Task
	for chunk := range slices.Chunk(arns, describeTasksPerCall) {
		out, err := im.ECS.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: chunk, Include: []ecstypes.TaskField{ecstypes.TaskFieldTags}})
		if err != nil {
			return fmt.Errorf("describe tasks: %w", err)
		}
		for _, t := range out.Tasks {
			if strings.HasPrefix(aws.ToString(t.Group), "service:") {
				continue // a service's task: the service import covers it
			}
			task := fromECS(cluster, t, at)
			if err := upsert(ctx, im.DB, task); err != nil {
				return err
			}
			seen[task.ARN] = true
			current = append(current, task)
		}
	}
	// A task that was running but is in neither list any more stopped while we were not looking, more than
	// an hour ago; say so rather than count it as running.
	if _, err := im.DB.ExecContext(ctx, `UPDATE ecs_tasks SET last_status = 'STOPPED', desired_status = 'STOPPED', stopped = ?,
		stop_code = CASE stop_code WHEN '' THEN 'Unknown' ELSE stop_code END,
		stopped_reason = CASE stopped_reason WHEN '' THEN ? ELSE stopped_reason END, updated = ?
		WHERE cluster = ? AND last_status != 'STOPPED' AND updated < ?`, at, goneReason, at, cluster, at); err != nil {
		return err
	}
	return im.writeClusterCounts(ctx, cluster, current, now)
}

// fromECS turns ECS's description of a task into ours.
func fromECS(cluster string, t ecstypes.Task, at int64) Task {
	arn := aws.ToString(t.TaskArn)
	task := Task{
		ARN: arn, Cluster: cluster, ID: lastPart(arn), Family: lastPart(aws.ToString(t.TaskDefinitionArn)),
		LaunchType: strings.ToLower(string(t.LaunchType)), LastStatus: aws.ToString(t.LastStatus), DesiredStatus: aws.ToString(t.DesiredStatus),
		StopCode: string(t.StopCode), StoppedReason: aws.ToString(t.StoppedReason), Tags: map[string]string{}, UpdatedMs: at,
	}
	if v := atof(aws.ToString(t.Cpu)); v > 0 {
		task.CPUUnits = &v
	}
	if v := atof(aws.ToString(t.Memory)); v > 0 {
		task.MemoryMiB = &v
	}
	ms := func(tm *time.Time) *int64 {
		if tm == nil || tm.IsZero() {
			return nil
		}
		v := tm.UnixMilli()
		return &v
	}
	task.CreatedMs, task.StartedMs, task.StoppedMs = ms(t.CreatedAt), ms(t.StartedAt), ms(t.StoppedAt)
	// The exit code that matters: a container's non-zero one if any, else a zero one.
	for _, c := range t.Containers {
		if c.ExitCode == nil {
			continue
		}
		v := int64(*c.ExitCode)
		if task.ExitCode == nil || (*task.ExitCode == 0 && v != 0) {
			task.ExitCode = &v
		}
	}
	for _, tag := range t.Tags {
		task.Tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	task.Failed = task.LastStatus == "STOPPED" && Failed(task.StopCode, task.ExitCode)
	return task
}

func upsert(ctx context.Context, db *sql.DB, t Task) error {
	tags, _ := json.Marshal(t.Tags)
	_, err := db.ExecContext(ctx, `INSERT INTO ecs_tasks (arn, cluster, task_id, family, launch_type, cpu_units, memory_mib, created, started, stopped,
		last_status, desired_status, stop_code, stopped_reason, exit_code, tags, updated) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (arn) DO UPDATE SET family = excluded.family, launch_type = excluded.launch_type, cpu_units = excluded.cpu_units,
		memory_mib = excluded.memory_mib, created = excluded.created, started = excluded.started, stopped = excluded.stopped,
		last_status = excluded.last_status, desired_status = excluded.desired_status, stop_code = excluded.stop_code,
		stopped_reason = excluded.stopped_reason, exit_code = excluded.exit_code, tags = excluded.tags, updated = excluded.updated`,
		t.ARN, t.Cluster, t.ID, t.Family, t.LaunchType, t.CPUUnits, t.MemoryMiB, t.CreatedMs, t.StartedMs, t.StoppedMs,
		t.LastStatus, t.DesiredStatus, t.StopCode, t.StoppedReason, t.ExitCode, string(tags), t.UpdatedMs)
	return err
}

// writeClusterCounts writes the cluster's running and pending tasks as listed now, the age of the oldest
// pending one, and how many started, stopped and failed in the last hour, under the cluster as a source.
func (im *Importer) writeClusterCounts(ctx context.Context, cluster string, current []Task, now time.Time) error {
	at := now.UnixMilli()
	var running, pend int
	oldest := 0.0
	for _, t := range current {
		switch {
		case t.LastStatus == "RUNNING":
			running++
		case slices.Contains(pending, t.LastStatus):
			pend++
			if t.CreatedMs != nil {
				oldest = max(oldest, float64(at-*t.CreatedMs)/1000)
			}
		}
	}
	hour := now.Add(-time.Hour).UnixMilli()
	var started, stopped int
	if err := im.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ecs_tasks WHERE cluster = ? AND started >= ?`, cluster, hour).Scan(&started); err != nil {
		return err
	}
	if err := im.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ecs_tasks WHERE cluster = ? AND stopped >= ?`, cluster, hour).Scan(&stopped); err != nil {
		return err
	}
	failed := 0
	recent, err := List(ctx, im.DB, cluster, "stopped")
	if err != nil {
		return err
	}
	for _, t := range recent {
		if t.Failed && t.StoppedMs != nil && *t.StoppedMs >= hour {
			failed++
		}
	}
	g := func(metric string, v float64) *pb.Series {
		return &pb.Series{Metric: metric, Labels: []*pb.Label{{Name: "cluster", Value: cluster}}, TimestampsMs: []int64{at}, Values: []float64{v}}
	}
	im.seq = max(uint64(now.UnixNano()), im.seq+1)
	_, err = im.Store.Ingest(ctx, &pb.PushRequest{Source: ClusterSource(cluster), Stream: TasksStream, Batches: []*pb.Batch{{Seq: im.seq, Series: []*pb.Series{
		g(ClusterTasksRunning, float64(running)), g(ClusterTasksPending, float64(pend)), g(ClusterOldestPending, oldest),
		g(ClusterTasksStartedHour, float64(started)), g(ClusterTasksStoppedHour, float64(stopped)), g(ClusterTasksFailedHour, float64(failed)),
	}}}})
	return err
}

// List reads the recorded standalone tasks: of one cluster or all (cluster ""), and running ones (state
// "running": not stopped), stopped ones ("stopped") or all (""), newest first.
func List(ctx context.Context, db *sql.DB, cluster, state string) ([]Task, error) {
	q := `SELECT arn, cluster, task_id, family, launch_type, cpu_units, memory_mib, created, started, stopped, last_status, desired_status,
		stop_code, stopped_reason, exit_code, tags, updated, source, cpu_pct, mem_bytes, peak_cpu_pct, peak_mem_bytes FROM ecs_tasks WHERE 1 = 1`
	var args []any
	if cluster != "" {
		q += ` AND cluster = ?`
		args = append(args, cluster)
	}
	switch state {
	case "running":
		q += ` AND last_status != 'STOPPED'`
	case "stopped":
		q += ` AND last_status = 'STOPPED'`
	}
	q += ` ORDER BY COALESCE(stopped, started, created, updated) DESC`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		var tags string
		if err := rows.Scan(&t.ARN, &t.Cluster, &t.ID, &t.Family, &t.LaunchType, &t.CPUUnits, &t.MemoryMiB, &t.CreatedMs, &t.StartedMs, &t.StoppedMs,
			&t.LastStatus, &t.DesiredStatus, &t.StopCode, &t.StoppedReason, &t.ExitCode, &tags, &t.UpdatedMs,
			&t.Source, &t.CPUPct, &t.MemBytes, &t.PeakCPUPct, &t.PeakMemBytes); err != nil {
			return nil, err
		}
		t.Tags = map[string]string{}
		json.Unmarshal([]byte(tags), &t.Tags)
		t.Failed = t.LastStatus == "STOPPED" && Failed(t.StopCode, t.ExitCode)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Querier is the part of the store the import reads the task-mode agents' numbers from.
type Querier interface {
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error)
}

// joinTaskUse copies what task-mode agents pushed in the last few minutes onto their tasks' records: the
// source, the latest CPU and memory, and the highest of each, kept after the task stops.
func (im *Importer) joinTaskUse(ctx context.Context, now time.Time) error {
	window := max(5*time.Minute, 2*time.Duration(im.Config.Every))
	type use struct {
		source         string
		cpu, mem       float64
		peakCPU, peakM float64
		hasCPU, hasMem bool
	}
	byTask := map[string]*use{}
	for _, metric := range []string{"task.cpu.utilization", "task.memory.used_bytes"} {
		series, err := im.Series.Query(ctx, now.Add(-window).UnixMilli(), now.UnixMilli(), labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric))
		if err != nil {
			return err
		}
		for _, sr := range series {
			id := sr.Labels.Get("task_id")
			if id == "" || len(sr.Points) == 0 {
				continue
			}
			u := byTask[id]
			if u == nil {
				u = &use{source: sr.Labels.Get("source")}
				byTask[id] = u
			}
			last := sr.Points[len(sr.Points)-1].V
			peak := last
			for _, p := range sr.Points {
				peak = max(peak, p.V)
			}
			if metric == "task.cpu.utilization" {
				u.cpu, u.peakCPU, u.hasCPU = last, peak, true
			} else {
				u.mem, u.peakM, u.hasMem = last, peak, true
			}
		}
	}
	for id, u := range byTask {
		nullable := func(ok bool, v float64) any {
			if !ok {
				return nil
			}
			return v
		}
		if _, err := im.DB.ExecContext(ctx, `UPDATE ecs_tasks SET source = ?,
			cpu_pct = COALESCE(?, cpu_pct), mem_bytes = COALESCE(?, mem_bytes),
			peak_cpu_pct = MAX(COALESCE(peak_cpu_pct, 0), COALESCE(?, 0)), peak_mem_bytes = MAX(COALESCE(peak_mem_bytes, 0), COALESCE(?, 0))
			WHERE task_id = ?`, u.source, nullable(u.hasCPU, u.cpu), nullable(u.hasMem, u.mem), nullable(u.hasCPU, u.peakCPU), nullable(u.hasMem, u.peakM), id); err != nil {
			return err
		}
	}
	return nil
}
