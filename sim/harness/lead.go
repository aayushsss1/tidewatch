package harness

import (
	"time"

	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

// PrescaleLookback is how far before an event starts the prescale lead time looks for
// capacity. A workload that already has the capacity at the start of the window reports
// exactly this lead.
const PrescaleLookback = 2 * time.Hour

// Span is the window of one override, as the harness saw it in the override store.
type Span struct{ Start, End time.Time }

// LeadTimes are the lead-time metrics of one workload's run. A zero Has flag means the
// metric is undefined for the run (reported as an empty CSV cell, not 0).
type LeadTimes struct {
	// Prescale is event start minus the first time, within [start - PrescaleLookback, end of
	// the event's hold], at which ready replicas x pod capacity covered the event's peak
	// offered load. Negative when that capacity arrived after the event started. HasPrescale
	// is false when it never arrived before the hold ended.
	Prescale    time.Duration
	HasPrescale bool
	// Override is event start minus the earliest start of an override that overlaps the
	// event window [start, end of hold]. HasOverride is false when no override does.
	Override    time.Duration
	HasOverride bool
}

// eventWindow returns the window of the scenario's first event as seen by workload w, or
// false when the scenario has no event or w has its own trace (the event is injected on
// the lead and reaches the other workloads through their lag). Only the first event is
// measured when a scenario has several.
func eventWindow(sc *scenario.Scenario, w scenario.Workload, lead bool) (start, end time.Time, ok bool) {
	if len(sc.Events) == 0 || (!lead && w.Trace != nil) {
		return time.Time{}, time.Time{}, false
	}
	e := sc.Events[0]
	lag := time.Duration(0)
	if !lead {
		lag = w.Lag
	}
	start = sc.Epoch.Add(e.Start + lag)
	return start, start.Add(e.Ramp + e.Hold), true
}

// ComputeLead computes the lead times of a workload for the event window [start, end].
// samples are the accounted steps (T is the end of the slot whose offered load is Load),
// capacity the true per-pod capacity. The event's peak offered load is the highest sample
// load with T in [start, end]; capacity is checked on samples with T in
// [start - PrescaleLookback, end]. With no sample in the event window nothing is defined.
func ComputeLead(samples []cluster.Sample, capacity float64, start, end time.Time, overrides []Span) LeadTimes {
	var lt LeadTimes
	peak, found := 0.0, false
	for _, s := range samples {
		if !s.T.Before(start) && !s.T.After(end) && (!found || s.Load > peak) {
			peak, found = s.Load, true
		}
	}
	if !found {
		return lt
	}
	from := start.Add(-PrescaleLookback)
	for _, s := range samples {
		if s.T.Before(from) || s.T.After(end) {
			continue
		}
		if float64(s.Ready)*capacity >= peak {
			lt.Prescale, lt.HasPrescale = start.Sub(s.T), true
			break
		}
	}
	for _, o := range overrides {
		if o.Start.Before(end) && o.End.After(start) {
			if d := start.Sub(o.Start); !lt.HasOverride || d > lt.Override {
				lt.Override, lt.HasOverride = d, true
			}
		}
	}
	return lt
}
