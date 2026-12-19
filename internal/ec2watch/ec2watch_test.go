package ec2watch

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

type fakeStore struct {
	last map[string]time.Time
	ids  map[string]string // source -> the instance id its host.info carries
}

func (f *fakeStore) Sources() []store.Source {
	var out []store.Source
	for name, t := range f.last {
		out = append(out, store.Source{Name: name, LastPush: t.UnixMilli()})
	}
	return out
}

func (f *fakeStore) Query(_ context.Context, mint, maxt int64, _ ...*labels.Matcher) ([]store.Series, error) {
	var out []store.Series
	for src, id := range f.ids {
		// host.info was sent with the host's last push.
		if t := f.last[src].UnixMilli(); t >= mint && t <= maxt {
			out = append(out, store.Series{Labels: labels.FromStrings(store.NameLabel, "host.info", "source", src, "instance_id", id),
				Points: []store.Point{{T: t, V: 1}}})
		}
	}
	return out, nil
}

type fakeEC2 struct {
	states map[string]types.InstanceStateName
	asked  [][]string
}

func (f *fakeEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	ids := in.Filters[0].Values
	f.asked = append(f.asked, ids)
	var insts []types.Instance
	for _, id := range ids {
		if st, ok := f.states[id]; ok {
			insts = append(insts, types.Instance{InstanceId: &id, State: &types.InstanceState{Name: st}})
		}
	}
	return &ec2.DescribeInstancesOutput{Reservations: []types.Reservation{{Instances: insts}}}, nil
}

func TestASilentHostIsRetiredOnceEC2SaysItsInstanceIsTerminated(t *testing.T) {
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "wt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	retired, err := store.OpenRetired(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	st := &fakeStore{last: map[string]time.Time{}, ids: map[string]string{}}
	api := &fakeEC2{states: map[string]types.InstanceStateName{}}
	w := &Watcher{DB: db, Store: st, Retired: retired, EC2: api, Now: func() time.Time { return now }}
	poll := func() {
		t.Helper()
		if err := w.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(src string) string { return retired.All()[src].Reason }

	// Five hosts report, each with an instance id but the Mac.
	for src, id := range map[string]string{"old": "i-old", "stopped": "i-stopped", "quiet": "i-quiet", "elsewhere": "i-elsewhere", "forgotten": "i-forgotten"} {
		st.last[src], st.ids[src] = now, id
	}
	st.last["mac"] = now
	for _, id := range []string{"i-old", "i-stopped", "i-quiet", "i-forgotten"} {
		api.states[id] = types.InstanceStateNameRunning
	}
	// i-elsewhere is in another account or region: EC2 here never shows it.
	poll()
	if len(api.asked) != 1 || len(api.asked[0]) != 5 {
		t.Fatalf("the first look should ask once about each new instance: %v", api.asked)
	}
	if len(retired.All()) != 0 {
		t.Fatalf("nothing is silent yet: %v", retired.All())
	}
	// Nothing silent and nothing new: only the one EC2 has not shown yet is asked about again.
	poll()
	if got := api.asked[len(api.asked)-1]; len(got) != 1 || got[0] != "i-elsewhere" {
		t.Errorf("asked %v, want only the instance not yet seen", got)
	}

	// All go silent. One is terminated, one only stopped, one still runs, one EC2 never knew, and one EC2
	// has since forgotten (it keeps a terminated instance about an hour).
	api.states["i-old"] = types.InstanceStateNameTerminated
	api.states["i-stopped"] = types.InstanceStateNameStopped
	delete(api.states, "i-forgotten")
	now = now.Add(30 * time.Second)
	poll()
	if len(retired.All()) != 0 {
		t.Fatalf("30 s of silence is too soon to ask: %v", retired.All())
	}
	now = now.Add(30 * time.Second)
	poll()
	if gone("old") != store.RetiredTerminated || gone("forgotten") != store.RetiredTerminated {
		t.Errorf("a terminated instance, and one EC2 showed before and no longer knows, retire: %v", retired.All())
	}
	for _, src := range []string{"stopped", "quiet", "elsewhere", "mac"} {
		if gone(src) != "" {
			t.Errorf("%s was retired (%s): only a terminated instance is", src, gone(src))
		}
	}
	// A retired host is not asked about again.
	before := len(api.asked)
	poll()
	for _, ids := range api.asked[before:] {
		for _, id := range ids {
			if id == "i-old" || id == "i-forgotten" {
				t.Errorf("asked again about %s, already retired", id)
			}
		}
	}
	// shutting-down ends only in terminated.
	api.states["i-quiet"] = types.InstanceStateNameShuttingDown
	poll()
	if gone("quiet") != store.RetiredTerminated {
		t.Errorf("a shutting-down instance retires: %v", retired.All())
	}
	// A source whose series are gone is forgotten here too.
	delete(st.last, "stopped")
	poll()
	var n int
	db.QueryRow(`SELECT count(*) FROM ec2_instances WHERE source = 'stopped'`).Scan(&n)
	if n != 0 {
		t.Error("a source that is gone should leave ec2_instances")
	}
	// A name reused by a replacement starts over: its new instance must be seen before it can be missed.
	st.ids["elsewhere"], st.last["elsewhere"] = "i-new", now
	api.states["i-new"] = types.InstanceStateNameRunning
	poll()
	var id string
	var seen bool
	db.QueryRow(`SELECT instance_id, seen FROM ec2_instances WHERE source = 'elsewhere'`).Scan(&id, &seen)
	if id != "i-new" || !seen {
		t.Errorf("elsewhere is %s seen=%v, want i-new seen", id, seen)
	}
}
