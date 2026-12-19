// Package alarm evaluates alarm rules against the stored series and emails when they fire and resolve.
package alarm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Kinds of rule.
const (
	Threshold = "threshold" // an aggregate over a window compared to a value, held for a duration
	Increase  = "increase"  // a series' rise over a window compared to a value
	Absence   = "absence"   // no push from a source for a while
	Age       = "age"       // a pushed unix timestamp older than a limit
	Probe     = "probe"     // a probe failing several times in a row
)

// Duration reads "15m" style values from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

type Rule struct {
	Name string `yaml:"name" json:"name"`
	Kind string `yaml:"kind" json:"kind"`

	Metric    string            `yaml:"metric" json:"metric,omitempty"`
	DivideBy  string            `yaml:"divide_by" json:"divide_by,omitempty"`
	Match     map[string]string `yaml:"match" json:"match,omitempty"`
	Aggregate string            `yaml:"aggregate" json:"aggregate,omitempty"` // avg, max, min, last
	Window    Duration          `yaml:"window" json:"window,omitempty"`
	Op        string            `yaml:"op" json:"op,omitempty"`
	Value     float64           `yaml:"value" json:"value"`
	For       Duration          `yaml:"for" json:"for,omitempty"`

	// Groups are the groups whose sources the rule watches; empty means every source. ExcludeGroups is the
	// other way round: every source but those in these groups, a source in no group included. A rule takes
	// one or the other, and a probe rule neither.
	Groups        []string `yaml:"groups" json:"groups,omitempty"`
	ExcludeGroups []string `yaml:"exclude_groups" json:"exclude_groups,omitempty"`

	// Absence:
	After Duration `yaml:"after" json:"after,omitempty"`

	OlderThan Duration `yaml:"older_than" json:"older_than,omitempty"`

	ProbeName string `yaml:"probe" json:"probe,omitempty"`
	Failures  int    `yaml:"failures" json:"failures,omitempty"`
}

// HTTPProbe and SQLProbe are run by package probe; they live in the rules file beside the rules on them.
type HTTPProbe struct {
	Name         string   `yaml:"name" json:"name"`
	URL          string   `yaml:"url" json:"url"`
	Every        Duration `yaml:"every" json:"every"`
	Timeout      Duration `yaml:"timeout" json:"timeout"`
	ExpectStatus int      `yaml:"expect_status" json:"expect_status"`
}

type SQLProbe struct {
	Name string `yaml:"name" json:"name"`
	// DSNEnv names the environment variable holding the connection string, so no password is in the file.
	DSNEnv string   `yaml:"dsn_env" json:"dsn_env"`
	Every  Duration `yaml:"every" json:"every"`
}

// NotifyEntry is one address on the rules file's notify list and the kinds of email it receives. In the
// file it is either a plain address, which receives alarms only, or {email, alarms, deploy_start,
// deploy_end}.
type NotifyEntry struct {
	Email       string `yaml:"email" json:"email"`
	Alarms      bool   `yaml:"alarms" json:"alarms"`
	DeployStart bool   `yaml:"deploy_start" json:"deploy_start"`
	DeployEnd   bool   `yaml:"deploy_end" json:"deploy_end"`
}

func (n *NotifyEntry) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		*n = NotifyEntry{Email: node.Value, Alarms: true}
		return nil
	case yaml.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			switch k := node.Content[i].Value; k {
			case "email", "alarms", "deploy_start", "deploy_end":
			default:
				return fmt.Errorf("line %d: notify entry has unknown field %q", node.Content[i].Line, k)
			}
		}
		type plain NotifyEntry
		return node.Decode((*plain)(n))
	}
	return fmt.Errorf("line %d: a notify entry is an address or {email, alarms, deploy_start, deploy_end}", node.Line)
}

type Rules struct {
	// Notify is who gets email, and which kinds.
	Notify []NotifyEntry `yaml:"notify" json:"notify"`
	Rules  []Rule        `yaml:"rules" json:"rules"`
	Probes struct {
		HTTP []HTTPProbe `yaml:"http" json:"http"`
		SQL  []SQLProbe  `yaml:"sql" json:"sql"`
	} `yaml:"probes" json:"probes"`
	// Imports are numbers the collector reads from elsewhere, such as AWS's for ECS services that have no
	// host to run an agent on.
	Imports struct {
		ECS *ECSImport `yaml:"ecs" json:"ecs,omitempty"`
		EC2 *EC2Watch  `yaml:"ec2" json:"ec2,omitempty"`
	} `yaml:"imports" json:"imports"`
}

// EC2Watch asks EC2, with the collector's own AWS credentials (ec2:DescribeInstances), about each silent
// host that reported an EC2 instance id, and retires those whose instance is terminated (package ec2watch).
type EC2Watch struct {
	// Region holds the instances; empty uses the collector's AWS region.
	Region string `yaml:"region" json:"region,omitempty"`
	// Every is how often to ask (default 1m, at least 15s).
	Every Duration `yaml:"every" json:"every,omitempty"`
}

// DefaultEC2Every is how often the EC2 watch asks when the rules file does not say.
const DefaultEC2Every = time.Minute

// ECSImport reads each ECS service's task counts and size from the ECS API and its CPU and memory
// utilization from CloudWatch, with the collector's own AWS credentials.
type ECSImport struct {
	// Region holds the services; empty uses the collector's AWS region.
	Region string `yaml:"region" json:"region,omitempty"`
	// Every is how often to read; CloudWatch has a point a minute, so at least 1m (the default).
	Every Duration `yaml:"every" json:"every,omitempty"`
	// Clusters limits the import to these clusters by name; empty is every cluster.
	Clusters []string `yaml:"clusters" json:"clusters,omitempty"`
	// Tasks names the clusters whose standalone tasks (started with RunTask, not by a service) to track,
	// one by one; "*" is every cluster. Empty tracks none.
	Tasks []string `yaml:"tasks" json:"tasks,omitempty"`
	// KeepStopped is how long a stopped task stays listed (default 24h).
	KeepStopped Duration `yaml:"keep_stopped" json:"keep_stopped,omitempty"`
}

// DefaultKeepStopped is how long a stopped standalone task stays listed when the rules file does not say.
const DefaultKeepStopped = 24 * time.Hour

// DefaultECSEvery is how often the ECS import reads when the rules file does not say.
const DefaultECSEvery = time.Minute

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func LoadRules(path string) (*Rules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRules(data)
}

// ParseRules reads a rules file and checks every rule has what its kind needs.
func ParseRules(data []byte) (*Rules, error) {
	var r Rules
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("rules: %w", err)
	}
	var errs []error
	for _, n := range r.Notify {
		if !strings.Contains(n.Email, "@") {
			errs = append(errs, fmt.Errorf("notify: %q is not an email address", n.Email))
		} else if !n.Alarms && !n.DeployStart && !n.DeployEnd {
			errs = append(errs, fmt.Errorf("notify: %s receives no kind of email", n.Email))
		}
	}
	if e := r.Imports.ECS; e != nil {
		if e.Every == 0 {
			e.Every = Duration(DefaultECSEvery)
		} else if time.Duration(e.Every) < time.Minute {
			errs = append(errs, fmt.Errorf("imports: ecs: every must be at least 1m, the period of CloudWatch's ECS metrics"))
		}
		switch {
		case e.KeepStopped == 0:
			e.KeepStopped = Duration(DefaultKeepStopped)
		case e.KeepStopped < 0:
			errs = append(errs, fmt.Errorf("imports: ecs: keep_stopped must be positive"))
		}
	}
	if e := r.Imports.EC2; e != nil {
		if e.Every == 0 {
			e.Every = Duration(DefaultEC2Every)
		} else if time.Duration(e.Every) < 15*time.Second {
			errs = append(errs, fmt.Errorf("imports: ec2: every must be at least 15s"))
		}
	}
	seen := map[string]bool{}
	for i := range r.Rules {
		rule := &r.Rules[i]
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("rule %q: %s", rule.Name, fmt.Sprintf(format, a...)))
		}
		if !nameRE.MatchString(rule.Name) || seen[rule.Name] {
			bad("needs a unique lower-case name")
		}
		if rule.Name == MustStayRule {
			bad("is the name of the collector's own rule for hosts marked as must stay up")
		}
		seen[rule.Name] = true
		if len(rule.Groups) > 0 && len(rule.ExcludeGroups) > 0 {
			bad("takes groups or exclude_groups, not both")
		}
		switch rule.Kind {
		case Threshold, Increase:
			if rule.Metric == "" || rule.Window <= 0 {
				bad("needs metric and window")
			}
			if rule.Op != ">" && rule.Op != "<" && rule.Op != ">=" && rule.Op != "<=" {
				bad("op must be >, <, >= or <=")
			}
			if rule.Kind == Threshold {
				switch rule.Aggregate {
				case "":
					rule.Aggregate = "avg"
				case "avg", "max", "min", "last":
				default:
					bad("aggregate must be avg, max, min or last")
				}
			}
		case Absence:
			if rule.After <= 0 {
				bad("needs after")
			}
		case Age:
			if rule.Metric == "" || rule.OlderThan <= 0 {
				bad("needs metric and older_than")
			}
		case Probe:
			if rule.ProbeName == "" {
				bad("needs probe")
			}
			if len(rule.Groups) > 0 || len(rule.ExcludeGroups) > 0 {
				bad("a probe rule watches a probe, not sources, so it takes no groups")
			}
			if rule.Failures <= 0 {
				rule.Failures = 1
			}
		default:
			bad("unknown kind %q", rule.Kind)
		}
	}
	return &r, errors.Join(errs...)
}

// Tenant limits on rules an organization other than the home one edits in the dashboard.
const (
	TenantMaxRules  = 50
	TenantMaxProbes = 10
	TenantMinEvery  = 30 * time.Second
)

// ParseTenantRules reads rules an organization other than the home one keeps in the dashboard. They may
// hold rules and HTTP checks only: an import reads with the collector's own AWS credentials, an SQL check
// with its environment, and a notify list would send the collector's mail to any address, so those stay
// with the home organization's rules file; each member chooses their own mail instead.
func ParseTenantRules(data []byte) (*Rules, error) {
	r, err := ParseRules(data)
	if err != nil {
		return nil, err
	}
	var errs []error
	if len(r.Notify) > 0 {
		errs = append(errs, errors.New("notify: each member chooses their own email in their profile; a notify list is not available here"))
	}
	if len(r.Probes.SQL) > 0 {
		errs = append(errs, errors.New("probes: sql checks are not available here"))
	}
	if r.Imports.ECS != nil {
		errs = append(errs, errors.New("imports: not available here"))
	}
	if len(r.Rules) > TenantMaxRules {
		errs = append(errs, fmt.Errorf("rules: at most %d", TenantMaxRules))
	}
	if len(r.Probes.HTTP) > TenantMaxProbes {
		errs = append(errs, fmt.Errorf("probes: at most %d http checks", TenantMaxProbes))
	}
	for _, p := range r.Probes.HTTP {
		if d := time.Duration(p.Every); d != 0 && d < TenantMinEvery {
			errs = append(errs, fmt.Errorf("probes: %s: every must be at least %s", p.Name, TenantMinEvery))
		}
		if !strings.HasPrefix(p.URL, "https://") && !strings.HasPrefix(p.URL, "http://") {
			errs = append(errs, fmt.Errorf("probes: %s: url must start with http:// or https://", p.Name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return r, nil
}
