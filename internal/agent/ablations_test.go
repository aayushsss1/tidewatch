package agent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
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
		{"zero value", Ablations{}, nil},
		{"no notes", Ablations{NoNotes: true}, []string{"get_ops_notes"}},
		{"no memory", Ablations{NoMemory: true}, []string{"find_similar_episodes"}},
		{"no track records", Ablations{NoTrackRecords: true}, nil}, // handled in the tools, not removed
		{"no grouping", Ablations{NoGrouping: true}, nil},          // handled in the manager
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
		{"no grouping", Options{NoGrouping: true}, false, 1},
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

func TestInvestigator_AblationsChangeOnlyTheirInput(t *testing.T) {
	f := newFixture(t, v1.ModeActive, "Auto", "frontend-abl")
	base := toolNames(tools.For(nil, tools.Scope{}))
	incident := func() *Incident {
		inc := f.incident("frontend-abl")
		inc.Members[f.uids["frontend-abl"]].Triggers = append(inc.Members[f.uids["frontend-abl"]].Triggers,
			signal.Trigger{Type: signal.ContextDue, Detail: "NOTE-TEXT-MARKER"})
		return inc
	}
	run := func(a Ablations) llm.TurnRequest {
		f.prov.Calls = nil
		f.iv.Ablations = a
		f.iv.Breaker = NewBreaker(5, 2*time.Minute, f.clk)
		f.script("no_action", map[string]any{kReason: "x", kConf: 0.9}, 100)
		f.prov.Turns = f.prov.Turns[len(f.prov.Turns)-1:]
		f.iv.Investigate(f.ctx, incident(), f.deadline())
		if len(f.prov.Calls) == 0 {
			t.Fatal("provider not called")
		}
		return f.prov.Calls[0]
	}
	names := func(r llm.TurnRequest) []string {
		out := make([]string, len(r.Tools))
		for i, d := range r.Tools {
			out[i] = d.Name
		}
		slices.Sort(out)
		return out
	}
	zero := run(Ablations{})
	if !slices.Equal(names(zero), base) {
		t.Errorf("zero value tools = %v, want %v", names(zero), base)
	}
	if !strings.Contains(zero.Messages[0].Text, "ContextDue(NOTE-TEXT-MARKER)") {
		t.Errorf("zero value brief lost the note trigger: %s", zero.Messages[0].Text)
	}
	if got := names(run(Ablations{NoNotes: true})); !slices.Equal(got, without(base, "get_ops_notes")) {
		t.Errorf("NoNotes tools = %v", got)
	}
	if got := names(run(Ablations{NoMemory: true})); !slices.Equal(got, without(base, "find_similar_episodes")) {
		t.Errorf("NoMemory tools = %v", got)
	}
	for _, a := range []Ablations{{NoTrackRecords: true}, {NoGrouping: true}} {
		if got := names(run(a)); !slices.Equal(got, base) {
			t.Errorf("%+v changed the tool list: %v", a, got)
		}
	}
}
