package deploy

import (
	"fmt"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
)

// Alarm is an alarm that fired on a deployment's scope during its window.
type Alarm struct {
	Rule   string `json:"rule"`
	Key    string `json:"key"`
	Source string `json:"source"`
	// Times is how often it fired, and FiredMs when it first did.
	Times   int   `json:"times"`
	FiredMs int64 `json:"fired_ms"`
	// ClearedMs is when it last cleared, null while it fires or when it was firing as the window ended.
	ClearedMs *int64 `json:"cleared_ms"`
}

// fired fills in the alarms of each of ds from the alarm history, which keeps every change whether or not it
// was emailed.
func (s *Service) fired(ds []Deployment) error {
	if s.Alarms == nil || len(ds) == 0 {
		return nil
	}
	byID := map[string]*Deployment{}
	args := []any{s.now().Unix(), alarm.OverrunRule, alarm.StatePending}
	for i := range ds {
		byID[ds[i].ID] = &ds[i]
		args = append(args, ds[i].ID)
	}
	rows, err := s.DB.Query(`SELECT d.id, h.at, h.rule, h.key, h.source, h.state FROM deployments d
		JOIN alarm_history h ON h.at BETWEEN d.started / 1000 AND COALESCE(d.ended / 1000, ?)
		WHERE h.rule != ? AND h.state != ? AND d.id IN (?`+strings.Repeat(`, ?`, len(ds)-1)+`) ORDER BY h.id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	groups := s.groups()
	for rows.Next() {
		var id, state string
		var at int64
		var a Alarm
		if err := rows.Scan(&id, &at, &a.Rule, &a.Key, &a.Source, &state); err != nil {
			return err
		}
		d := byID[id]
		if d.Scope.Covers(a.Source, groups) {
			d.change(a, state, at*1000)
		}
	}
	return rows.Err()
}

// change takes one line of the alarm history into d's alarms. An alarm that clears without having fired in
// the window was firing before it, and is not d's.
func (d *Deployment) change(a Alarm, state string, at int64) {
	var known *Alarm
	for i := range d.Alarms {
		if d.Alarms[i].Rule == a.Rule && d.Alarms[i].Key == a.Key {
			known = &d.Alarms[i]
		}
	}
	switch {
	case state != alarm.StateFiring:
		if known != nil {
			known.ClearedMs = &at
		}
	case known != nil:
		known.Times, known.ClearedMs = known.Times+1, nil
	default:
		a.Times, a.FiredMs = 1, at
		d.Alarms = append(d.Alarms, a)
	}
}

func alarmsText(d Deployment) string {
	if len(d.Alarms) == 0 {
		return "Alarms that fired: none\n"
	}
	clock := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04:05 MST") }
	var b strings.Builder
	fmt.Fprintf(&b, "Alarms that fired: %d\n", len(d.Alarms))
	for _, a := range d.Alarms {
		times := ""
		if a.Times > 1 {
			times = fmt.Sprintf("%d times from ", a.Times)
		}
		fmt.Fprintf(&b, "  %s  %s  fired %s%s", a.Rule, a.Key, times, clock(a.FiredMs))
		if a.ClearedMs != nil {
			fmt.Fprintf(&b, ", cleared %s\n", clock(*a.ClearedMs))
		} else {
			b.WriteString(", still firing at the end\n")
		}
	}
	return b.String()
}
