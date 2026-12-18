// Package collect reads host metrics from /proc and /sys.
package collect

import (
	"slices"
	"strings"
)

// Kind says how a value behaves over time.
type Kind uint8

const (
	Gauge Kind = iota
	// Counter only goes up, except when its source restarts.
	Counter
)

func (k Kind) String() string {
	if k == Counter {
		return "counter"
	}
	return "gauge"
}

type Label struct {
	Name  string
	Value string
}

// Sample is one value of one series at collection time. The caller stamps the time.
type Sample struct {
	Metric string
	Labels []Label
	Kind   Kind
	Value  float64
}

// Key identifies the series: the metric and its labels in a fixed order.
func (s Sample) Key() string {
	var b strings.Builder
	b.WriteString(s.Metric)
	labels := slices.Clone(s.Labels)
	slices.SortFunc(labels, func(a, b Label) int { return strings.Compare(a.Name, b.Name) })
	for _, l := range labels {
		b.WriteByte(' ')
		b.WriteString(l.Name)
		b.WriteByte('=')
		b.WriteString(l.Value)
	}
	return b.String()
}

func gauge(metric string, v float64, labels ...Label) Sample {
	return Sample{Metric: metric, Labels: labels, Kind: Gauge, Value: v}
}

func counter(metric string, v float64, labels ...Label) Sample {
	return Sample{Metric: metric, Labels: labels, Kind: Counter, Value: v}
}

func label(name, value string) Label { return Label{Name: name, Value: value} }
