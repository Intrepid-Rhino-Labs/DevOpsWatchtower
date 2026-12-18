// Package ecsimport reads ECS services' numbers from AWS, for services that have no host to run an agent
// on (Fargate): task counts and task size from the ECS API, and CPU and memory utilization from CloudWatch's
// AWS/ECS metrics, which AWS publishes for every service each minute. Each service is a source of its own.
package ecsimport

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Metric names the import writes. Utilization is a percentage of the task's reserved CPU or memory.
const (
	CPUUtilization    = "ecs.service.cpu_utilization"
	MemoryUtilization = "ecs.service.memory_utilization"
	TasksRunning      = "ecs.service.tasks_running"
	TasksDesired      = "ecs.service.tasks_desired"
	TasksPending      = "ecs.service.tasks_pending"
	CPUUnits          = "ecs.service.cpu_units"
	MemoryBytes       = "ecs.service.memory_bytes"
	Info              = "ecs.service.info"
)

// Stream is the push stream the import writes under, one per source.
const Stream = "ecs-import"

// ECSAPI is the part of the ECS client the import uses.
type ECSAPI interface {
	ListClusters(context.Context, *ecs.ListClustersInput, ...func(*ecs.Options)) (*ecs.ListClustersOutput, error)
	ListServices(context.Context, *ecs.ListServicesInput, ...func(*ecs.Options)) (*ecs.ListServicesOutput, error)
	DescribeServices(context.Context, *ecs.DescribeServicesInput, ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error)
	DescribeTaskDefinition(context.Context, *ecs.DescribeTaskDefinitionInput, ...func(*ecs.Options)) (*ecs.DescribeTaskDefinitionOutput, error)
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

// CloudWatchAPI is the part of the CloudWatch client the import uses.
type CloudWatchAPI interface {
	GetMetricData(context.Context, *cloudwatch.GetMetricDataInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error)
}

// Ingester is the part of the store the import writes to.
type Ingester interface {
	Ingest(ctx context.Context, req *pb.PushRequest) (*pb.PushResponse, error)
}

type Importer struct {
	Store Ingester
	// DB keeps standalone tasks (the ecs_tasks table); needed when Config.Tasks names any cluster.
	DB *sql.DB
	// Series, when set, is read for the task-mode agents' numbers, to join to the tasks' records.
	Series     Querier
	ECS        ECSAPI
	CloudWatch CloudWatchAPI
	Config     alarm.ECSImport
	Now        func() time.Time
	Logger     *slog.Logger

	seq      uint64
	last     map[string]int64 // series key -> the newest timestamp written, ms
	taskDefs map[string]taskSize
}

type taskSize struct{ cpu, memMiB float64 }

type service struct {
	cluster, name, source       string
	taskDef, family, launchType string
	desired, running, pending   int32
	size                        taskSize
}

func (im *Importer) now() time.Time {
	if im.Now != nil {
		return im.Now()
	}
	return time.Now()
}

func (im *Importer) logger() *slog.Logger {
	if im.Logger != nil {
		return im.Logger
	}
	return slog.Default()
}

// Run reads now and then every Config.Every until ctx ends.
func (im *Importer) Run(ctx context.Context) {
	every := time.Duration(im.Config.Every)
	if every <= 0 {
		every = alarm.DefaultECSEvery
	}
	for {
		if err := im.Poll(ctx); err != nil && ctx.Err() == nil {
			im.logger().Warn("ecs import", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Poll reads every service once and writes what is new.
func (im *Importer) Poll(ctx context.Context) error {
	if im.last == nil {
		im.last = map[string]int64{}
		im.taskDefs = map[string]taskSize{}
	}
	now := im.now()
	var err error
	if len(im.Config.Tasks) > 0 && im.DB != nil {
		err = im.pollTasks(ctx, now)
	}
	services, serr := im.services(ctx)
	err = joinErr(err, serr)
	if len(services) == 0 {
		return err
	}
	util, cwErr := im.utilization(ctx, services, now)
	for _, s := range services {
		if werr := im.write(ctx, s, util, now); werr != nil {
			err = joinErr(err, fmt.Errorf("%s: %w", s.source, werr))
		}
	}
	return joinErr(err, cwErr)
}

func joinErr(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return fmt.Errorf("%w; %w", a, b)
	}
}

// services lists the configured clusters (or all of them) and describes each one's services.
func (im *Importer) services(ctx context.Context) ([]service, error) {
	clusters := slices.Clone(im.Config.Clusters)
	if len(clusters) == 0 {
		var err error
		if clusters, err = im.listClusters(ctx); err != nil {
			return nil, err
		}
	}
	slices.Sort(clusters)
	var out []service
	var errs error
	for _, cluster := range clusters {
		svcs, err := im.clusterServices(ctx, cluster)
		if err != nil {
			errs = joinErr(errs, fmt.Errorf("cluster %s: %w", cluster, err))
		}
		out = append(out, svcs...)
	}
	return out, errs
}

// listClusters names every cluster in the region.
func (im *Importer) listClusters(ctx context.Context) ([]string, error) {
	var clusters []string
	var token *string
	for {
		out, err := im.ECS.ListClusters(ctx, &ecs.ListClustersInput{NextToken: token})
		if err != nil {
			return nil, fmt.Errorf("list clusters: %w", err)
		}
		for _, arn := range out.ClusterArns {
			clusters = append(clusters, lastPart(arn))
		}
		if token = out.NextToken; token == nil {
			return clusters, nil
		}
	}
}

func (im *Importer) clusterServices(ctx context.Context, cluster string) ([]service, error) {
	var arns []string
	var token *string
	for {
		out, err := im.ECS.ListServices(ctx, &ecs.ListServicesInput{Cluster: aws.String(cluster), NextToken: token, MaxResults: aws.Int32(100)})
		if err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
		arns = append(arns, out.ServiceArns...)
		if token = out.NextToken; token == nil {
			break
		}
	}
	var out []service
	for chunk := range slices.Chunk(arns, 10) { // DescribeServices takes at most 10
		desc, err := im.ECS.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: aws.String(cluster), Services: chunk})
		if err != nil {
			return out, fmt.Errorf("describe services: %w", err)
		}
		for _, d := range desc.Services {
			name := aws.ToString(d.ServiceName)
			s := service{cluster: cluster, name: name, source: ServiceSource(name), taskDef: aws.ToString(d.TaskDefinition),
				launchType: strings.ToLower(string(d.LaunchType)), desired: d.DesiredCount, running: d.RunningCount, pending: d.PendingCount}
			s.family = lastPart(s.taskDef)
			s.size, _ = im.size(ctx, s.taskDef)
			out = append(out, s)
		}
	}
	return out, nil
}

// size is a task definition's reserved CPU units and memory, read once per revision: the task-level
// values, or the sum of its containers' when the task sets none.
func (im *Importer) size(ctx context.Context, arn string) (taskSize, error) {
	if arn == "" {
		return taskSize{}, nil
	}
	if sz, ok := im.taskDefs[arn]; ok {
		return sz, nil
	}
	out, err := im.ECS.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{TaskDefinition: aws.String(arn)})
	if err != nil || out.TaskDefinition == nil {
		return taskSize{}, err
	}
	td := out.TaskDefinition
	sz := taskSize{cpu: atof(aws.ToString(td.Cpu)), memMiB: atof(aws.ToString(td.Memory))}
	if sz.cpu == 0 || sz.memMiB == 0 {
		var cpu, mem float64
		for _, c := range td.ContainerDefinitions {
			cpu += float64(c.Cpu)
			mem += float64(aws.ToInt32(c.Memory))
		}
		sz.cpu = max(sz.cpu, cpu)
		sz.memMiB = max(sz.memMiB, mem)
	}
	im.taskDefs[arn] = sz
	return sz, nil
}

type points struct {
	ts []time.Time
	v  []float64
}

// utilization reads every service's CPU and memory utilization for the last few periods in one
// GetMetricData call per 250 services (500 queries), keyed by source and metric.
func (im *Importer) utilization(ctx context.Context, services []service, now time.Time) (map[string]points, error) {
	every := time.Duration(im.Config.Every)
	lookback := max(10*time.Minute, 3*every)
	out := map[string]points{}
	var errs error
	for chunk := range slices.Chunk(services, 250) {
		var queries []cwtypes.MetricDataQuery
		keys := map[string]string{}
		for i, s := range chunk {
			for _, m := range []struct{ id, cw, ours string }{{"c", "CPUUtilization", CPUUtilization}, {"m", "MemoryUtilization", MemoryUtilization}} {
				id := fmt.Sprintf("%s%d", m.id, i)
				keys[id] = s.source + "|" + m.ours
				queries = append(queries, cwtypes.MetricDataQuery{
					Id: aws.String(id),
					MetricStat: &cwtypes.MetricStat{
						Metric: &cwtypes.Metric{Namespace: aws.String("AWS/ECS"), MetricName: aws.String(m.cw), Dimensions: []cwtypes.Dimension{
							{Name: aws.String("ClusterName"), Value: aws.String(s.cluster)},
							{Name: aws.String("ServiceName"), Value: aws.String(s.name)},
						}},
						Period: aws.Int32(60),
						Stat:   aws.String("Average"),
					},
				})
			}
		}
		var token *string
		for {
			res, err := im.CloudWatch.GetMetricData(ctx, &cloudwatch.GetMetricDataInput{
				MetricDataQueries: queries, StartTime: aws.Time(now.Add(-lookback)), EndTime: aws.Time(now),
				ScanBy: cwtypes.ScanByTimestampAscending, NextToken: token,
			})
			if err != nil {
				errs = joinErr(errs, fmt.Errorf("get metric data: %w", err))
				break
			}
			for _, r := range res.MetricDataResults {
				key, ok := keys[aws.ToString(r.Id)]
				if !ok {
					continue
				}
				p := out[key]
				p.ts = append(p.ts, r.Timestamps...)
				p.v = append(p.v, r.Values...)
				out[key] = p
			}
			if token = res.NextToken; token == nil {
				break
			}
		}
	}
	return out, errs
}

// write sends one service's counts and size as of now, and the utilization points newer than any
// already written.
func (im *Importer) write(ctx context.Context, s service, util map[string]points, now time.Time) error {
	at := now.UnixMilli()
	cluster := &pb.Label{Name: "cluster", Value: s.cluster}
	gauge := func(metric string, v float64, labels ...*pb.Label) *pb.Series {
		return &pb.Series{Metric: metric, Labels: append([]*pb.Label{cluster}, labels...), TimestampsMs: []int64{at}, Values: []float64{v}}
	}
	series := []*pb.Series{
		gauge(TasksRunning, float64(s.running)),
		gauge(TasksDesired, float64(s.desired)),
		gauge(TasksPending, float64(s.pending)),
		gauge(Info, 1, &pb.Label{Name: "launch_type", Value: s.launchType}, &pb.Label{Name: "task_definition", Value: s.family}),
	}
	if s.size.cpu > 0 {
		series = append(series, gauge(CPUUnits, s.size.cpu))
	}
	if s.size.memMiB > 0 {
		series = append(series, gauge(MemoryBytes, s.size.memMiB*1024*1024))
	}
	for _, metric := range []string{CPUUtilization, MemoryUtilization} {
		key := s.source + "|" + metric
		p := util[key]
		idx := make([]int, len(p.ts))
		for i := range idx {
			idx[i] = i
		}
		slices.SortFunc(idx, func(a, b int) int { return p.ts[a].Compare(p.ts[b]) })
		x := &pb.Series{Metric: metric, Labels: []*pb.Label{cluster}}
		for _, i := range idx {
			if ms := p.ts[i].UnixMilli(); ms > im.last[key] {
				x.TimestampsMs = append(x.TimestampsMs, ms)
				x.Values = append(x.Values, p.v[i])
			}
		}
		if len(x.TimestampsMs) > 0 {
			series = append(series, x)
		}
	}
	im.seq = max(uint64(now.UnixNano()), im.seq+1)
	if _, err := im.Store.Ingest(ctx, &pb.PushRequest{Source: s.source, Stream: Stream, Batches: []*pb.Batch{{Seq: im.seq, Series: series}}}); err != nil {
		return err
	}
	for _, x := range series {
		if x.Metric == CPUUtilization || x.Metric == MemoryUtilization {
			im.last[s.source+"|"+x.Metric] = x.TimestampsMs[len(x.TimestampsMs)-1]
		}
	}
	return nil
}

// ClusterPrefix starts the source name of a cluster's task counts, and ServicePrefix a service's. No
// pushed source can carry either, since push token names are [a-z0-9._-], so a cluster or service never
// shares a source with a host of the same name, nor with each other.
const (
	ClusterPrefix = "ecs:"
	ServicePrefix = "ecs-service:"
)

// ClusterSource is the source a cluster's task counts are stored under: ecs:<cluster>. Before v0.10.0 it
// was the bare cluster name.
func ClusterSource(cluster string) string { return ClusterPrefix + SourceName(cluster) }

// ServiceSource is the source a service's numbers are stored under: ecs-service:<service>. Before v0.11.0
// it was the bare service name.
func ServiceSource(service string) string { return ServicePrefix + SourceName(service) }

// Leftover is true for a source the import wrote under a bare name before those prefixes: its series stay
// until retention drops them, but it is no source of its own, so the fleet and absence rules pass it by.
// A host of the same name takes its source back with its next push.
func Leftover(src store.Source) bool {
	switch src.Stream {
	case Stream:
		return !strings.HasPrefix(src.Name, ServicePrefix)
	case TasksStream:
		return !strings.HasPrefix(src.Name, ClusterPrefix)
	}
	return false
}

// SourceName turns a service name into a source name: lower case letters, digits, dots, dashes and
// underscores, starting with a letter or digit, at most 63 characters.
func SourceName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.TrimLeft(b.String(), "._-")
	if len(s) > 63 {
		s = s[:63]
	}
	if s == "" {
		s = "service"
	}
	return s
}

func lastPart(arn string) string {
	if i := strings.LastIndex(arn, "/"); i >= 0 {
		return arn[i+1:]
	}
	return arn
}

func atof(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}
