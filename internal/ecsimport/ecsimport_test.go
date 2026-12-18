package ecsimport

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// fakeECS has two clusters; "lab" lists its services over two pages. tasks holds each cluster's
// tasks for ListTasks and DescribeTasks.
type fakeECS struct {
	taskDefCalls int
	tasks        map[string][]ecstypes.Task
}

func (f *fakeECS) ListTasks(_ context.Context, in *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	var arns []string
	for _, t := range f.tasks[aws.ToString(in.Cluster)] {
		if aws.ToString(t.DesiredStatus) == string(in.DesiredStatus) {
			arns = append(arns, aws.ToString(t.TaskArn))
		}
	}
	// Running tasks come over two pages, one at a time, as a big cluster's would.
	if in.DesiredStatus == ecstypes.DesiredStatusRunning && len(arns) > 1 {
		if in.NextToken == nil {
			return &ecs.ListTasksOutput{TaskArns: arns[:1], NextToken: aws.String("more")}, nil
		}
		return &ecs.ListTasksOutput{TaskArns: arns[1:]}, nil
	}
	return &ecs.ListTasksOutput{TaskArns: arns}, nil
}

func (f *fakeECS) DescribeTasks(_ context.Context, in *ecs.DescribeTasksInput, _ ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	var out []ecstypes.Task
	for _, t := range f.tasks[aws.ToString(in.Cluster)] {
		if slices.Contains(in.Tasks, aws.ToString(t.TaskArn)) {
			if !slices.Contains(in.Include, ecstypes.TaskFieldTags) {
				t.Tags = nil
			}
			out = append(out, t)
		}
	}
	return &ecs.DescribeTasksOutput{Tasks: out}, nil
}

func (f *fakeECS) ListClusters(_ context.Context, in *ecs.ListClustersInput, _ ...func(*ecs.Options)) (*ecs.ListClustersOutput, error) {
	return &ecs.ListClustersOutput{ClusterArns: []string{"arn:aws:ecs:us-east-1:1:cluster/prod", "arn:aws:ecs:us-east-1:1:cluster/lab"}}, nil
}

func (f *fakeECS) ListServices(_ context.Context, in *ecs.ListServicesInput, _ ...func(*ecs.Options)) (*ecs.ListServicesOutput, error) {
	switch aws.ToString(in.Cluster) {
	case "prod":
		return &ecs.ListServicesOutput{ServiceArns: []string{"arn:aws:ecs:us-east-1:1:service/prod/api"}}, nil
	case "lab":
		if in.NextToken == nil {
			return &ecs.ListServicesOutput{ServiceArns: []string{"arn:aws:ecs:us-east-1:1:service/lab/Web_App"}, NextToken: aws.String("p2")}, nil
		}
		return &ecs.ListServicesOutput{ServiceArns: []string{"arn:aws:ecs:us-east-1:1:service/lab/worker"}}, nil
	}
	return nil, errors.New("no such cluster")
}

func (f *fakeECS) DescribeServices(_ context.Context, in *ecs.DescribeServicesInput, _ ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error) {
	var out []ecstypes.Service
	for _, arn := range in.Services {
		name := lastPart(arn)
		out = append(out, ecstypes.Service{ServiceName: aws.String(name), TaskDefinition: aws.String("arn:aws:ecs:us-east-1:1:task-definition/" + name + ":7"),
			LaunchType: ecstypes.LaunchTypeFargate, DesiredCount: 2, RunningCount: 1, PendingCount: 1})
	}
	return &ecs.DescribeServicesOutput{Services: out}, nil
}

func (f *fakeECS) DescribeTaskDefinition(_ context.Context, in *ecs.DescribeTaskDefinitionInput, _ ...func(*ecs.Options)) (*ecs.DescribeTaskDefinitionOutput, error) {
	f.taskDefCalls++
	if strings.Contains(aws.ToString(in.TaskDefinition), "worker") {
		// No task-level size: the containers' add up.
		return &ecs.DescribeTaskDefinitionOutput{TaskDefinition: &ecstypes.TaskDefinition{ContainerDefinitions: []ecstypes.ContainerDefinition{
			{Cpu: 256, Memory: aws.Int32(512)}, {Cpu: 128, Memory: aws.Int32(256)}}}}, nil
	}
	return &ecs.DescribeTaskDefinitionOutput{TaskDefinition: &ecstypes.TaskDefinition{Cpu: aws.String("512"), Memory: aws.String("1024")}}, nil
}

// fakeCW answers each query with points a minute apart ending at end, newest first, as CloudWatch may.
type fakeCW struct {
	fail bool
	end  time.Time
	n    int
}

func (f *fakeCW) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	if f.fail {
		return nil, errors.New("throttled")
	}
	var out []cwtypes.MetricDataResult
	for _, q := range in.MetricDataQueries {
		r := cwtypes.MetricDataResult{Id: q.Id}
		for i := 0; i < f.n; i++ {
			r.Timestamps = append(r.Timestamps, f.end.Add(-time.Duration(i)*time.Minute))
			base := 10.0
			if aws.ToString(q.MetricStat.Metric.MetricName) == "MemoryUtilization" {
				base = 50
			}
			r.Values = append(r.Values, base+float64(f.n-i))
		}
		out = append(out, r)
	}
	return &cloudwatch.GetMetricDataOutput{MetricDataResults: out}, nil
}

type fakeStore struct {
	mu   sync.Mutex
	reqs []*pb.PushRequest
}

func (f *fakeStore) Ingest(_ context.Context, req *pb.PushRequest) (*pb.PushResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	return &pb.PushResponse{}, nil
}

// series finds one metric's series in the pushes for a source since push index from.
func (f *fakeStore) series(source, metric string, from int) []*pb.Series {
	var out []*pb.Series
	for _, r := range f.reqs[from:] {
		if r.Source != source {
			continue
		}
		for _, s := range r.Batches[0].Series {
			if s.Metric == metric {
				out = append(out, s)
			}
		}
	}
	return out
}

func label(s *pb.Series, name string) string {
	for _, l := range s.Labels {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

func TestImportReadsServicesSizesAndUtilization(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 30, 0, time.UTC)
	ecsAPI, cw, st := &fakeECS{}, &fakeCW{end: now.Truncate(time.Minute).Add(-time.Minute), n: 3}, &fakeStore{}
	im := &Importer{Store: st, ECS: ecsAPI, CloudWatch: cw, Config: alarm.ECSImport{Every: alarm.Duration(time.Minute)}, Now: func() time.Time { return now }}
	if err := im.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	sources := map[string]bool{}
	for _, r := range st.reqs {
		sources[r.Source] = true
		if r.Stream != Stream {
			t.Errorf("stream %q", r.Stream)
		}
	}
	// Both clusters, the second page of lab's services, and Web_App made a valid source name.
	if len(sources) != 3 || !sources["ecs-service:api"] || !sources["ecs-service:web_app"] || !sources["ecs-service:worker"] {
		t.Fatalf("sources = %v", sources)
	}
	api := st.series("ecs-service:api", TasksRunning, 0)
	if len(api) != 1 || api[0].Values[0] != 1 || label(api[0], "cluster") != "prod" {
		t.Errorf("api tasks running = %+v", api)
	}
	if mem := st.series("ecs-service:api", MemoryBytes, 0); len(mem) != 1 || mem[0].Values[0] != 1024*1024*1024 {
		t.Errorf("api memory = %+v, want 1 GiB from the task-level 1024 MiB", mem)
	}
	if cpu := st.series("ecs-service:worker", CPUUnits, 0); len(cpu) != 1 || cpu[0].Values[0] != 384 {
		t.Errorf("worker cpu units = %+v, want 384 from its containers", cpu)
	}
	info := st.series("ecs-service:api", Info, 0)
	if len(info) != 1 || label(info[0], "launch_type") != "fargate" || label(info[0], "task_definition") != "api:7" {
		t.Errorf("info = %+v", info)
	}
	// Utilization comes oldest first, whatever order CloudWatch gave.
	u := st.series("ecs-service:api", CPUUtilization, 0)
	if len(u) != 1 || len(u[0].TimestampsMs) != 3 || u[0].TimestampsMs[0] >= u[0].TimestampsMs[2] || u[0].Values[0] != 11 || u[0].Values[2] != 13 {
		t.Fatalf("api cpu utilization = %+v", u)
	}

	// A minute later CloudWatch has one more point; the overlap is not written again, and task
	// definitions are not described again.
	calls := ecsAPI.taskDefCalls
	mark := len(st.reqs)
	now = now.Add(time.Minute)
	cw.end = cw.end.Add(time.Minute)
	if err := im.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	u = st.series("ecs-service:api", CPUUtilization, mark)
	if len(u) != 1 || len(u[0].TimestampsMs) != 1 || u[0].TimestampsMs[0] != cw.end.UnixMilli() {
		t.Errorf("second poll wrote %+v, want only the newest point", u)
	}
	if ecsAPI.taskDefCalls != calls {
		t.Errorf("task definitions described %d more times", ecsAPI.taskDefCalls-calls)
	}
}

func TestImportClusterFilterAndCloudWatchFailure(t *testing.T) {
	now := time.Now()
	st := &fakeStore{}
	im := &Importer{Store: st, ECS: &fakeECS{}, CloudWatch: &fakeCW{fail: true}, Config: alarm.ECSImport{Clusters: []string{"prod"}}, Now: func() time.Time { return now }}
	err := im.Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "throttled") {
		t.Errorf("err = %v, want the CloudWatch error", err)
	}
	if len(st.reqs) != 1 || st.reqs[0].Source != "ecs-service:api" {
		t.Fatalf("pushes = %d (%v), want api only", len(st.reqs), st.reqs)
	}
	// Counts still go in without CloudWatch.
	if len(st.series("ecs-service:api", TasksDesired, 0)) != 1 || len(st.series("ecs-service:api", CPUUtilization, 0)) != 0 {
		t.Errorf("series = %v", st.reqs[0].Batches[0].Series)
	}
}

func TestSourceName(t *testing.T) {
	for in, want := range map[string]string{
		"mesh-prod-api": "mesh-prod-api", "Web_App": "web_app", "my service!": "my-service-", "--x": "x",
		strings.Repeat("a", 70): strings.Repeat("a", 63), "": "service",
	} {
		if got := SourceName(in); got != want {
			t.Errorf("SourceName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRulesTakeTheECSImport(t *testing.T) {
	r, err := alarm.ParseRules([]byte("imports:\n  ecs:\n    region: us-east-1\n    clusters: [prod]\n"))
	if err != nil || r.Imports.ECS == nil || time.Duration(r.Imports.ECS.Every) != alarm.DefaultECSEvery || r.Imports.ECS.Region != "us-east-1" {
		t.Fatalf("rules = %+v, %v", r, err)
	}
	if _, err := alarm.ParseRules([]byte("imports:\n  ecs:\n    every: 30s\n")); err == nil || !strings.Contains(err.Error(), "at least 1m") {
		t.Errorf("every 30s: %v, want refused", err)
	}
}
