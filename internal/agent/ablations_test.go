package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
	"github.com/aayushsss1/tidewatch/internal/signal"
	"github.com/aayushsss1/tidewatch/pkg/forecast"
	"github.com/aayushsss1/tidewatch/pkg/llm"
	"github.com/aayushsss1/tidewatch/pkg/tools"
)

func toolNames(ts []llm.Tool) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Def().Name
	}
	slices.Sort(out)
	return out
}

func without(names []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(drop, n) })
}

func TestAblations_FilterToolsRemovesExactlyOneInput(t *testing.T) {
	all := tools.For(nil, tools.Scope{})
	full := toolNames(all)
	if len(full) != 12 {
		t.Fatalf("production tool list = %d, want 12", len(full))
	}
	for _, c := range []struct {
		name string
		abl  Ablations
		drop []string
	}{
		{nZero, Ablations{}, nil},
		{nNoNotes, Ablations{NoNotes: true}, []string{"get_ops_notes"}},
		{"no memory", Ablations{NoMemory: true}, []string{"find_similar_episodes"}},
		{"no track records", Ablations{NoTrackRecords: true}, nil}, // handled in the tools, not removed
		{nNoGrouping, Ablations{NoGrouping: true}, nil},            // handled in the manager
	} {
		got := toolNames(c.abl.filterTools(all))
		if want := without(full, c.drop...); !slices.Equal(got, want) {
			t.Errorf("%s: tools = %v, want %v", c.name, got, want)
		}
	}
	if len(toolNames(all)) != 12 {
		t.Error("filterTools must not modify its input")
	}
}

func TestAblations_NoNotesDropsContextDueOnly(t *testing.T) {
	cd := signal.Trigger{Type: signal.ContextDue, Detail: "Flash sale at 08:00 UTC, expect ~5x"}
	fb := signal.Trigger{Type: signal.ForecastBreach}
	if (Ablations{}).dropsTrigger(cd) {
		t.Error("zero value must drop nothing")
	}
	for _, a := range []Ablations{{NoTrackRecords: true}, {NoMemory: true}, {NoGrouping: true}} {
		if a.dropsTrigger(cd) {
			t.Errorf("%+v dropped ContextDue", a)
		}
	}
	a := Ablations{NoNotes: true}
	if !a.dropsTrigger(cd) || a.dropsTrigger(fb) {
		t.Error("NoNotes must drop ContextDue and keep other triggers")
	}
	for _, c := range []struct {
		abl  Ablations
		want int
	}{{Ablations{}, 2}, {Ablations{NoNotes: true}, 1}} {
		r := &Runner{abl: c.abl, in: make(chan signal.Trigger, 4)}
		r.Submit(cd)
		r.Submit(fb)
		if len(r.in) != c.want {
			t.Errorf("%+v: %d triggers reached the runner, want %d", c.abl, len(r.in), c.want)
		}
	}
}

func TestManager_NoGroupingKeepsWorkloadsApart(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	w := wave(40)
	src := &fakeSrc{m: map[types.UID]forecast.Series{"a": mkSeries(time.Minute, w), "b": mkSeries(time.Minute, w)}}
	for _, c := range []struct {
		name        string
		o           Options
		wantSame    bool
		wantMembers int
	}{
		{"production groups within the window", Options{}, true, 2},
		{nNoGrouping, Options{NoGrouping: true}, false, 1},
	} {
		m := NewManager(clk, NewCorrelator(src, clk), c.o)
		a, _ := m.Add(trig("shop", "a", clk.Now()))
		b, _ := m.Add(trig("shop", "b", clk.Now())) // same instant, perfectly correlated
		if (a.ID == b.ID) != c.wantSame || len(b.Members) != c.wantMembers {
			t.Errorf("%s: a=%s b=%s members=%d", c.name, a.ID, b.ID, len(b.Members))
		}
		a2, _ := m.Add(trig("shop", "a", clk.Now()))
		if a2.ID != a.ID {
			t.Errorf("%s: a later trigger of the same workload must join its own incident", c.name)
		}
	}
}

func TestManager_NoGroupingDisablesStorm(t *testing.T) {
	for _, noGroup := range []bool{false, true} {
		clk := clocktesting.NewFakeClock(t0)
		m := NewManager(clk, nil, Options{NoGrouping: noGroup})
		var started bool
		for i := range 25 {
			_, s := m.Add(trig("shop", string(rune('a'+i)), clk.Now()))
			started = started || s
		}
		if started == noGroup {
			t.Errorf("NoGrouping=%v: storm started = %v", noGroup, started)
		}
	}
}

func TestAblations_NoMemoryDropsEpisodeRefsFromProposeSchema(t *testing.T) {
	schemaOf := func(ts []llm.Tool) string {
		for _, x := range ts {
			if x.Def().Name == "propose_scaling" {
				return string(x.Def().InputSchema)
			}
		}
		t.Fatal("no propose_scaling")
		return ""
	}
	all := tools.For(nil, tools.Scope{})
	full, abl := schemaOf(all), schemaOf(Ablations{NoMemory: true}.filterTools(all))
	if !strings.Contains(full, "episodeRefs") || strings.Contains(abl, "episodeRefs") {
		t.Errorf("episodeRefs: production %v, ablated %v", strings.Contains(full, "episodeRefs"), strings.Contains(abl, "episodeRefs"))
	}
	if schemaOf(Ablations{NoNotes: true}.filterTools(all)) != full {
		t.Error("only NoMemory may change the propose_scaling schema")
	}
	if !strings.Contains(schemaOf(all), "episodeRefs") {
		t.Error("filterTools must not modify its input")
	}
}

const (
	nZero       = "zero value"
	nNoNotes    = "no notes"
	nNoGrouping = "no grouping"
	kWorkload   = "workload"
)

const noteMarker = "MARKERX flash sale 08:00 UTC expect ~5x"

func (f *fixture) ablatedRunner(a Ablations) *Runner {
	o := RunnerOptions{Workers: 1, Clock: f.clk, Provider: f.prov, Ablations: a}
	return NewRunner(f.c, f.c, f.eng, f.store, record.NewFakeRecorder(50), o)
}

func (f *fixture) trig(name string, typ signal.Type, detail string) signal.Trigger {
	tr := f.trigger(name, typ, f.clk.Now())
	tr.Detail = detail
	return tr
}

// requestText is everything the model was sent in call i: the system prompt, every message and the tool definitions.
func requestText(t *testing.T, req llm.TurnRequest) string {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func toolsOf(req llm.TurnRequest) []string {
	out := make([]string, len(req.Tools))
	for i, d := range req.Tools {
		out[i] = d.Name
	}
	slices.Sort(out)
	return out
}

// Through the real path (Submit, RunOnce, queue, Investigate), a note-driven trigger reaches the
// model only when notes are not ablated; every other ablation leaves it, and the tool list, intact
// except for the one input it removes.
func TestRunner_AblationsEndToEnd(t *testing.T) {
	base := toolNames(tools.For(nil, tools.Scope{}))
	var zeroBrief string
	for _, c := range []struct {
		name      string
		abl       Ablations
		wantTools []string
		wantNote  bool
	}{
		{nZero, Ablations{}, base, true},
		{nNoNotes, Ablations{NoNotes: true}, without(base, "get_ops_notes"), false},
		{"no memory", Ablations{NoMemory: true}, without(base, "find_similar_episodes"), true},
		{"no track records", Ablations{NoTrackRecords: true}, base, true},
		{nNoGrouping, Ablations{NoGrouping: true}, base, true},
	} {
		f := newFixture(t, v1.ModeActive, "Auto", "frontend-e2e-"+strings.ReplaceAll(c.name, " ", "-"))
		w := "frontend-e2e-" + strings.ReplaceAll(c.name, " ", "-")
		f.cleanEpisodes()
		r := f.ablatedRunner(c.abl)
		f.script("no_action", map[string]any{kReason: "x", kConf: 0.9}, 100)
		r.Submit(f.trig(w, signal.ContextDue, noteMarker))
		r.Submit(f.trig(w, signal.ForecastBreach, "breach in 5m"))
		r.RunOnce(f.ctx)
		if r.queue.Len() != 1 {
			t.Fatalf("%s: queue = %d, want 1", c.name, r.queue.Len())
		}
		r.work(t)
		if len(f.prov.Calls) == 0 {
			t.Fatalf("%s: provider not called", c.name)
		}
		req := f.prov.Calls[0]
		if got := toolsOf(req); !slices.Equal(got, c.wantTools) {
			t.Errorf("%s: tools = %v, want %v", c.name, got, c.wantTools)
		}
		all := requestText(t, req)
		if has := strings.Contains(all, "MARKERX"); has != c.wantNote {
			t.Errorf("%s: note text reaches the model = %v, want %v", c.name, has, c.wantNote)
		}
		if has := strings.Contains(all, "ContextDue"); has != c.wantNote {
			t.Errorf("%s: ContextDue reaches the model = %v, want %v", c.name, has, c.wantNote)
		}
		if c.name != nNoNotes && strings.Contains(all, "08:00 UTC") != true {
			t.Errorf("%s: brief lost the note trigger", c.name)
		}
		if c.name == nZero {
			zeroBrief = strings.ReplaceAll(req.Messages[0].Text, w, "W")
		}
		if c.wantNote && c.name != nZero {
			// the brief is identical to production's apart from the workload name and incident id
			got := strings.ReplaceAll(req.Messages[0].Text, w, "W")
			strip := func(s string) string { return s[strings.Index(s, "\n- "):] }
			if strip(got) != strip(zeroBrief) {
				t.Errorf("%s: brief differs from production:\n%s\n%s", c.name, got, zeroBrief)
			}
		}
	}
}

func TestRunner_NoNotesOpensNoIncidentForANoteAlone(t *testing.T) {
	for _, noNotes := range []bool{false, true} {
		w := fmt.Sprintf("frontend-solo-%v", noNotes)
		f := newFixture(t, v1.ModeActive, "Auto", w)
		r := f.ablatedRunner(Ablations{NoNotes: noNotes})
		r.Submit(f.trig(w, signal.ContextDue, noteMarker))
		r.RunOnce(f.ctx)
		if got, want := r.queue.Len(), map[bool]int{false: 1, true: 0}[noNotes]; got != want {
			t.Errorf("NoNotes=%v: queue = %d, want %d", noNotes, got, want)
		}
		if noNotes && len(r.mgr.incs) != 0 {
			t.Errorf("NoNotes: %d incidents opened for a note alone", len(r.mgr.incs))
		}
	}
}

// NoTrackRecords through the real source.Forecasts: compare_forecasts and get_forecast outputs
// carry no smape/coverage, and production's still do.
func TestInvestigator_NoTrackRecordsThroughRealSource(t *testing.T) {
	for _, omit := range []bool{false, true} {
		w := fmt.Sprintf("frontend-trk-%v", omit)
		f := newFixture(t, v1.ModeActive, "Auto", w)
		f.iv.Ablations = Ablations{NoTrackRecords: omit}
		f.script("compare_forecasts", map[string]any{kWorkload: w}, 100)
		f.script("get_forecast", map[string]any{kWorkload: w}, 100)
		f.script("no_action", map[string]any{kReason: "x", kConf: 0.9}, 100)
		f.iv.Investigate(f.ctx, f.incident(w), f.deadline())
		if len(f.prov.Calls) != 3 {
			t.Fatalf("omit=%v: %d calls, want 3", omit, len(f.prov.Calls))
		}
		last := requestText(t, f.prov.Calls[2])
		if !strings.Contains(last, "compare_forecasts") || !strings.Contains(last, `\"models\"`) {
			t.Fatalf("omit=%v: forecast tools returned no models: %s", omit, last)
		}
		has := strings.Contains(last, "smape") && strings.Contains(last, "coverage")
		if has == omit || (omit && (strings.Contains(last, "smape") || strings.Contains(last, "coverage"))) {
			t.Errorf("omit=%v: track record present = %v", omit, has)
		}
		if strings.Contains(last, `\"peak\"`) == false {
			t.Errorf("omit=%v: forecast peak missing", omit)
		}
	}
}
