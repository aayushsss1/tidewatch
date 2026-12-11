package harness

import (
	"time"

	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

// PrescaleLookback is how far before an event starts the prescale lead time looks for
// capacity. A workload that already has the capacity at the start of the window reports
// exactly this lead, or less when the run began later than that (the first accounted
// sample is one step after the scenario start; the lead is then measured from it).
const PrescaleLookback = 2 * time.Hour

// Span is the window of one override, as the harness saw it in the override store.
type Span struct{ Start, End time.Time }

// LeadTimes are the lead-time metrics of one workload's run. A zero Has flag means the
// metric is undefined for the run (reported as an empty CSV cell, not 0).
type LeadTimes struct {
	// Prescale is event start minus the time from which ready replicas x pod capacity
	// covered the event's peak offered load without interruption up to the event start
	// (looking back at most PrescaleLookback). If capacity was not there at the start, it is
	// the first time before the end of the event's hold that it was, and the value is
	// negative. HasPrescale is false when it never arrived before the hold ended.
	Prescale    time.Duration
	HasPrescale bool
	// Override is event start minus the earliest start of an override that is in force at
	// the event start (Start <= event start < End); it is never negative. HasOverride is
	// false when none is.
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
	// Window samples in time order. The lead is the start of the last uninterrupted stretch
	// of covered samples that reaches the event start, so a config that held capacity, shrank
	// and scaled up again late is not credited for the earlier stretch. When the last sample
	// at or before the start is not covered, it is the first covered sample after it (negative).
	var win []cluster.Sample
	for _, s := range samples {
		if !s.T.Before(from) && !s.T.After(end) {
			win = append(win, s)
		}
	}
	covered := func(s cluster.Sample) bool { return float64(s.Ready)*capacity >= peak }
	at := -1 // index of the last sample at or before the event start
	for i, s := range win {
		if !s.T.After(start) {
			at = i
		}
	}
	switch {
	case at >= 0 && covered(win[at]):
		i := at
		for i > 0 && covered(win[i-1]) {
			i--
		}
		lt.Prescale, lt.HasPrescale = start.Sub(win[i].T), true
	default:
		for i := at + 1; i < len(win); i++ {
			if covered(win[i]) {
				lt.Prescale, lt.HasPrescale = start.Sub(win[i].T), true
				break
			}
		}
	}
	// Override lead: only an override that already covers the event start counts, so a floor
	// that ended before the event, or began after it did, is not credited.
	for _, o := range overrides {
		if !o.Start.After(start) && o.End.After(start) {
			if d := start.Sub(o.Start); !lt.HasOverride || d > lt.Override {
				lt.Override, lt.HasOverride = d, true
			}
		}
	}
	return lt
}
