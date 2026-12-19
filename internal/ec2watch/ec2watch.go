// Package ec2watch retires a host whose EC2 instance is terminated. A host that stops on purpose says
// goodbye, but that is one try as the machine goes down, and a missed one left a server that was replaced
// listed as down for good. So for every silent host that said which EC2 instance it is (host.info's
// instance_id), the collector asks EC2, with its own AWS credentials, and retires those EC2 says are
// terminated: stopped on purpose, like a goodbye. A host marked as must stay up is retired too, which is
// what makes its alarm fire at once (alarm.MustStayRule) instead of ending it.
package ec2watch

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// API is the part of the EC2 client the watch uses.
type API interface {
	DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

// Store is what the watch reads sources and their host.info from.
type Store interface {
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error)
	Sources() []store.Source
}

// Retirer is the part of store.Retired the watch uses.
type Retirer interface {
	Retire(source, reason string, at time.Time) error
	All() map[string]store.Retirement
}

// DefaultEvery is how often the watch asks EC2 when the rules file does not say.
const DefaultEvery = time.Minute

// SilentAfter is how long a host must have been silent before EC2 is asked about it: three missed pushes
// of an agent that sends every 10 seconds, and well before an absence rule's few minutes.
const SilentAfter = 45 * time.Second

// inventoryBack is how far back to look for host.info, which an agent sends about every 100 minutes.
const inventoryBack = 3 * time.Hour

// batch is how many instance ids go in one DescribeInstances filter (EC2 takes up to 200 values).
const batch = 100

type Watcher struct {
	// DB keeps which instance each source is (the ec2_instances table), since host.info is only read back
	// a few hours and a host may be silent for longer before anyone looks.
	DB      *sql.DB
	Store   Store
	Retired Retirer
	EC2     API
	Every   time.Duration
	Now     func() time.Time
	Logger  *slog.Logger
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

// Run asks now and then every Every until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	every := w.Every
	if every <= 0 {
		every = DefaultEvery
	}
	for {
		if err := w.Poll(ctx); err != nil && ctx.Err() == nil {
			w.logger().Warn("ec2 watch", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

type known struct {
	id   string
	seen bool
}

// Poll notes which instance each host is, asks EC2 about the silent ones and those it has not yet seen
// there, and retires the silent ones whose instance is terminated.
func (w *Watcher) Poll(ctx context.Context) error {
	now := w.now()
	sources := map[string]store.Source{}
	for _, src := range w.Store.Sources() {
		sources[src.Name] = src
	}
	if err := w.learn(ctx, now); err != nil {
		return err
	}
	rows, err := w.DB.QueryContext(ctx, `SELECT source, instance_id, seen FROM ec2_instances`)
	if err != nil {
		return err
	}
	hosts := map[string]known{}
	for rows.Next() {
		var src string
		var k known
		if err := rows.Scan(&src, &k.id, &k.seen); err != nil {
			rows.Close()
			return err
		}
		hosts[src] = k
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	retired := w.Retired.All()
	silent := func(src string) bool {
		s, ok := sources[src]
		return ok && now.Sub(time.UnixMilli(s.LastPush)) > SilentAfter
	}
	// Ask about a host that is silent and not yet retired, and once about each that EC2 has not shown us:
	// an instance EC2 no longer knows is terminated only if this collector could see it while it lived.
	var ask []string
	asked := map[string]string{}
	for src, k := range hosts {
		if _, ok := sources[src]; !ok {
			// The source's series are gone (retention): forget its instance too.
			if _, err := w.DB.ExecContext(ctx, `DELETE FROM ec2_instances WHERE source = ?`, src); err != nil {
				return err
			}
			continue
		}
		if _, gone := retired[src]; gone {
			continue
		}
		if silent(src) || !k.seen {
			ask = append(ask, k.id)
			asked[k.id] = src
		}
	}
	if len(ask) == 0 {
		return nil
	}
	states, err := w.describe(ctx, ask)
	if err != nil {
		return err
	}
	for id, src := range asked {
		state, found := states[id]
		if found {
			if _, err := w.DB.ExecContext(ctx, `UPDATE ec2_instances SET seen = 1, state = ?, updated = ? WHERE source = ? AND instance_id = ?`,
				string(state), now.Unix(), src, id); err != nil {
				return err
			}
		}
		if !silent(src) {
			continue
		}
		// shutting-down ends in terminated and nowhere else. EC2 forgets a terminated instance after about
		// an hour, so one it showed us before and does not know now is terminated too.
		gone := found && (state == types.InstanceStateNameTerminated || state == types.InstanceStateNameShuttingDown)
		if !found && hosts[src].seen {
			gone = true
		}
		if !gone {
			continue
		}
		if err := w.Retired.Retire(src, store.RetiredTerminated, now); err != nil {
			return err
		}
		w.logger().Info("ec2 watch: retired a host whose instance is terminated", "source", src, "instance", id, "known_to_ec2", found)
	}
	return nil
}

// learn records the instance each host reported in its inventory. A source that reports a new instance
// (a name reused by a replacement) starts over as not yet seen.
func (w *Watcher) learn(ctx context.Context, now time.Time) error {
	series, err := w.Store.Query(ctx, now.Add(-inventoryBack).UnixMilli(), now.UnixMilli(),
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "host.info"))
	if err != nil {
		return err
	}
	newest := map[string]store.Series{}
	last := func(s store.Series) int64 {
		if len(s.Points) == 0 {
			return 0
		}
		return s.Points[len(s.Points)-1].T
	}
	for _, s := range series {
		src := s.Labels.Get("source")
		if src == "" || s.Labels.Get("instance_id") == "" || len(s.Points) == 0 {
			continue
		}
		if cur, ok := newest[src]; !ok || last(s) > last(cur) {
			newest[src] = s
		}
	}
	for src, s := range newest {
		if _, err := w.DB.ExecContext(ctx, `INSERT INTO ec2_instances (source, instance_id, seen, state, updated) VALUES (?, ?, 0, '', ?)
			ON CONFLICT (source) DO UPDATE SET instance_id = excluded.instance_id, seen = 0, state = '', updated = excluded.updated
			WHERE ec2_instances.instance_id != excluded.instance_id`, src, s.Labels.Get("instance_id"), now.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// describe asks EC2 for the state of each instance. It filters by id rather than naming the instances,
// since naming one EC2 does not know fails the whole call; with the filter such an id is only left out.
func (w *Watcher) describe(ctx context.Context, ids []string) (map[string]types.InstanceStateName, error) {
	out := map[string]types.InstanceStateName{}
	for len(ids) > 0 {
		n := min(batch, len(ids))
		in := &ec2.DescribeInstancesInput{Filters: []types.Filter{{Name: aws.String("instance-id"), Values: ids[:n]}}}
		ids = ids[n:]
		for {
			res, err := w.EC2.DescribeInstances(ctx, in)
			if err != nil {
				return nil, err
			}
			for _, r := range res.Reservations {
				for _, i := range r.Instances {
					if i.InstanceId != nil && i.State != nil {
						out[*i.InstanceId] = i.State.Name
					}
				}
			}
			if res.NextToken == nil || *res.NextToken == "" {
				break
			}
			in.NextToken = res.NextToken
		}
	}
	return out, nil
}
