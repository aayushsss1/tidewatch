package harness

import (
	"testing"
	"time"

	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

var leadT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// series builds one sample per minute from t0 with the given ready counts and loads.
func series(t0 time.Time, ready []int32, load func(i int) float64) []cluster.Sample {
	out := make([]cluster.Sample, len(ready))
	for i, r := range ready {
		out[i] = cluster.Sample{T: t0.Add(time.Duration(i) * time.Minute), Ready: r, Load: load(i)}
	}
	return out
}

// An event starts at minute 180 (3h), ramps for 2 minutes and holds for 30: end at minute 212.
// Load is 10 before it and 100 from minute 182 to 212. Pod capacity is 10, so 10 ready pods
// cover the peak.
func TestComputeLead(t *testing.T) {
	const capacity = 10.0
	start := leadT0.Add(180 * time.Minute)
	end := start.Add(32 * time.Minute)
	load := func(i int) float64 {
		if i >= 182 && i <= 212 {
			return 100
		}
		return 10
	}
	readyAt := func(first int) []int32 { // 2 pods until minute `first`, then 10
		r := make([]int32, 240)
		for i := range r {
			r[i] = 2
			if i >= first {
				r[i] = 10
			}
		}
		return r
	}
	cases := []struct {
		name      string
		firstFull int
		want      time.Duration
		has       bool
	}{
		{"capacity arrives 15 minutes early", 165, 15 * time.Minute, true},
		{"capacity at the event start is zero lead", 180, 0, true},
		{"capacity arrives 3 minutes late is negative", 183, -3 * time.Minute, true},
		{"capacity at the last minute of the hold", 212, -32 * time.Minute, true},
		{"capacity after the hold never counts", 213, 0, false},
		{"capacity before the lookback window is capped at 2h", 10, 2 * time.Hour, true},
		{"capacity that vanishes before the window is ignored", 239, 0, false},
	}
	for _, c := range cases {
		lt := ComputeLead(series(leadT0, readyAt(c.firstFull), load), capacity, start, end, nil)
		if lt.HasPrescale != c.has || (c.has && lt.Prescale != c.want) {
			t.Errorf("%s: prescale = %v (has %v), want %v (has %v)", c.name, lt.Prescale, lt.HasPrescale, c.want, c.has)
		}
		if lt.HasOverride {
			t.Errorf("%s: override lead without overrides", c.name)
		}
	}
}

func TestComputeLead_PeakIsTheEventWindowsHighestLoad(t *testing.T) {
	// A load spike of 500 two hours before the event must not raise the bar for the event's own 100.
	start := leadT0.Add(180 * time.Minute)
	ready := make([]int32, 240)
	for i := range ready {
		ready[i] = 10
	}
	load := func(i int) float64 {
		switch {
		case i == 100:
			return 500
		case i >= 182 && i <= 212:
			return 100
		}
		return 10
	}
	lt := ComputeLead(series(leadT0, ready, load), 10, start, start.Add(32*time.Minute), nil)
	if !lt.HasPrescale || lt.Prescale != 2*time.Hour {
		t.Errorf("prescale = %v (has %v), want 2h", lt.Prescale, lt.HasPrescale)
	}
}

func TestComputeLead_NoSamplesInTheEventWindow(t *testing.T) {
	start := leadT0.Add(10 * time.Hour)
	flat := series(leadT0, make([]int32, 60), func(int) float64 { return 1 })
	lt := ComputeLead(flat, 10, start, start.Add(time.Hour), nil)
	if lt != (LeadTimes{}) {
		t.Errorf("lead = %+v, want zero", lt)
	}
}

func TestComputeLead_OverrideLead(t *testing.T) {
	start := leadT0.Add(180 * time.Minute)
	end := start.Add(32 * time.Minute)
	ready := make([]int32, 240)
	flat := func(int) float64 { return 10 }
	at := func(min int) time.Time { return leadT0.Add(time.Duration(min) * time.Minute) }
	cases := []struct {
		name string
		ovs  []Span
		want time.Duration
		has  bool
	}{
		{"none", nil, 0, false},
		{"starts 20 minutes before", []Span{{at(160), at(240)}}, 20 * time.Minute, true},
		{"earliest covering one wins", []Span{{at(170), at(200)}, {at(150), at(185)}}, 30 * time.Minute, true},
		{"ended before the event", []Span{{at(100), at(179)}}, 0, false},
		{"ended exactly at the event start", []Span{{at(100), at(180)}}, 0, false},
		{"starts during the event does not cover its start", []Span{{at(190), at(230)}}, 0, false},
		{"starts exactly at the event start", []Span{{at(180), at(230)}}, 0, true},
		{"starts after the hold", []Span{{at(212), at(230)}}, 0, false},
		{"a non-covering early one is skipped", []Span{{at(100), at(120)}, {at(175), at(220)}}, 5 * time.Minute, true},
	}
	for _, c := range cases {
		lt := ComputeLead(series(leadT0, ready, flat), 10, start, end, c.ovs)
		if lt.HasOverride != c.has || (c.has && lt.Override != c.want) {
			t.Errorf("%s: override = %v (has %v), want %v (has %v)", c.name, lt.Override, lt.HasOverride, c.want, c.has)
		}
	}
}

func TestEventWindow(t *testing.T) {
	sc := &scenario.Scenario{
		Epoch: leadT0,
		Events: []scenario.Event{
			{Start: 4 * time.Hour, Ramp: 2 * time.Minute, Hold: 30 * time.Minute, Mult: 5},
			{Start: 5 * time.Hour, Ramp: time.Minute, Hold: time.Minute, Mult: 2},
		},
	}
	lead := scenario.Workload{Name: "frontend"}
	api := scenario.Workload{Name: "api", Lag: 90 * time.Second}
	own := scenario.Workload{Name: "other", Trace: &scenario.TraceSpec{}}

	s, e, ok := eventWindow(sc, lead, true)
	if !ok || !s.Equal(leadT0.Add(4*time.Hour)) || e.Sub(s) != 32*time.Minute {
		t.Errorf("lead window = %v..%v ok=%v: only the first event counts", s, e, ok)
	}
	s, e, ok = eventWindow(sc, api, false)
	if !ok || !s.Equal(leadT0.Add(4*time.Hour+90*time.Second)) || e.Sub(s) != 32*time.Minute {
		t.Errorf("lagged window = %v..%v ok=%v", s, e, ok)
	}
	if _, _, ok := eventWindow(sc, own, false); ok {
		t.Error("a workload with its own trace has no event")
	}
	if _, _, ok := eventWindow(&scenario.Scenario{Epoch: leadT0}, lead, true); ok {
		t.Error("a scenario without events has no window")
	}
}

func TestComputeLead_ShrunkThenLateScaleUpIsNotCredited(t *testing.T) {
	// 20 pods from the start of the window, 4 from minute 90, back to 10 at minute 183 (3 minutes
	// after the event start). The early stretch must not count: the lead is -3 minutes.
	start := leadT0.Add(180 * time.Minute)
	ready := make([]int32, 240)
	for i := range ready {
		switch {
		case i < 90:
			ready[i] = 20
		case i < 183:
			ready[i] = 4
		default:
			ready[i] = 10
		}
	}
	load := func(i int) float64 {
		if i >= 182 && i <= 212 {
			return 100
		}
		return 10
	}
	lt := ComputeLead(series(leadT0, ready, load), 10, start, start.Add(32*time.Minute), nil)
	if !lt.HasPrescale || lt.Prescale != -3*time.Minute {
		t.Errorf("prescale = %v (has %v), want -3m", lt.Prescale, lt.HasPrescale)
	}
	// Covered, a dip of one minute, covered again from minute 170: the lead is 10 minutes.
	for i := range ready {
		ready[i] = 10
	}
	ready[169] = 2
	lt = ComputeLead(series(leadT0, ready, load), 10, start, start.Add(32*time.Minute), nil)
	if lt.Prescale != 10*time.Minute {
		t.Errorf("after a dip: prescale = %v, want 10m", lt.Prescale)
	}
}
