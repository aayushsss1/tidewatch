package tools

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aayushsss1/tidewatch/pkg/llm"
)

type fakeSource struct {
	events int
	points int
}

func (f fakeSource) State(context.Context, WorkloadRef) (WorkloadState, error) {
	return WorkloadState{Replicas: 3, Ready: 3}, nil
}
func (f fakeSource) Forecasts(context.Context, WorkloadRef) (ForecastSet, error) {
	return ForecastSet{Models: []ModelForecast{{Name: "hw", Peak: 10}}}, nil
}
func (f fakeSource) Related(context.Context, WorkloadRef) ([]Related, error)  { return nil, nil }
func (f fakeSource) Outcomes(context.Context, WorkloadRef) ([]Outcome, error) { return nil, nil }
func (f fakeSource) Events(context.Context, WorkloadRef, time.Duration) ([]Event, error) {
	out := make([]Event, f.events)
	for i := range out {
		out[i] = Event{
			Reason: "BackOff", Type: "Warning", Count: int32(i), LastSeen: time.Unix(int64(i), 0).UTC(),
			Message: strings.Repeat("m", 300),
		}
	}
	return out, nil
}
func (f fakeSource) Rollouts(context.Context, WorkloadRef) ([]Rollout, error) { return nil, nil }
func (f fakeSource) OpsNotes(context.Context) (string, error)                 { return "notes", nil }
func (f fakeSource) SimilarEpisodes(context.Context, WorkloadRef) ([]EpisodeSummary, error) {
	return nil, nil
}
func (f fakeSource) QueryRange(_ context.Context, _ string, _, _ time.Duration) (Series, error) {
	s := Series{}
	for i := 0; i < f.points; i++ {
		s.Points = append(s.Points, Point{T: int64(i), V: float64(i)})
	}
	return s, nil
}

const qm1h = `{"promql":"x{namespace=\"shop\"}","range":"1h","step":"15s"}`

var webArg = json.RawMessage(`{"workload":"web"}`)

var scope = Scope{Policy: "shop.p", Namespaces: []string{"shop"}, Workloads: []WorkloadRef{{"shop", "web"}}}

func find(t *testing.T, ts []llm.Tool, name string) llm.Tool {
	t.Helper()
	for _, x := range ts {
		if x.Def().Name == name {
			return x
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func TestTools_TwelveDefinitionsWithSchemas(t *testing.T) {
	ts := For(fakeSource{}, scope)
	if len(ts) != 12 {
		t.Fatalf("got %d", len(ts))
	}
	term := 0
	for _, x := range ts {
		d := x.Def()
		var s map[string]any
		if err := json.Unmarshal(d.InputSchema, &s); err != nil || s["type"] != "object" {
			t.Errorf("%s schema bad: %v", d.Name, err)
		}
		if _, ok := s["properties"]; !ok {
			t.Errorf("%s no properties", d.Name)
		}
		if x.Terminal() {
			term++
		}
	}
	if term != 2 {
		t.Fatalf("terminal=%d", term)
	}
	for _, n := range []string{"propose_scaling", "no_action"} {
		if out, err := find(t, ts, n).Run(context.Background(), nil); err != nil || out != "ok" {
			t.Errorf("%s run: %q %v", n, out, err)
		}
	}
}

func TestTools_RejectsOutOfScopeWorkload(t *testing.T) {
	ts := For(fakeSource{}, scope)
	_, err := find(t, ts, "get_workload_state").Run(context.Background(), json.RawMessage(`{"workload":"other"}`))
	if err == nil || err.Error() != "workload not in incident scope" {
		t.Fatalf("err=%v", err)
	}
	out, err := find(t, ts, "get_workload_state").Run(context.Background(), webArg)
	if err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("%q %v", out, err)
	}
}

func TestQueryMetrics_RequiresNamespaceMatcher(t *testing.T) {
	tl := find(t, For(fakeSource{points: 3}, scope), "query_metrics")
	run := func(q string) error {
		in, _ := json.Marshal(map[string]any{"promql": q, "range": "10m", "step": "1m"})
		_, err := tl.Run(context.Background(), in)
		return err
	}
	if run(`sum(rate(x[1m]))`) == nil {
		t.Error("missing ns accepted")
	}
	if err := run(`sum(rate(x{namespace="shop"}[1m]))`); err != nil {
		t.Errorf("ok query rejected: %v", err)
	}
	for _, q := range []string{
		`x{namespace="kube-system"}`, `x{namespace=~"shop|kube-system"}`, `x{namespace!="shop"}`,
		`x{namespace="shop"} + y`, `x{`,
	} {
		if run(q) == nil {
			t.Errorf("accepted %s", q)
		}
	}
	in := `{"promql":"x{namespace=\"shop\"}","range":"48h","step":"1m"}`
	if _, err := tl.Run(context.Background(), json.RawMessage(in)); err == nil {
		t.Error("48h accepted")
	}
	in = `{"promql":"x{namespace=\"shop\"}","range":"1h","step":"5s"}`
	if _, err := tl.Run(context.Background(), json.RawMessage(in)); err == nil {
		t.Error("5s step accepted")
	}
}

func TestQueryMetrics_DownsamplesTo200(t *testing.T) {
	tl := find(t, For(fakeSource{points: 1000}, scope), "query_metrics")
	out, err := tl.Run(context.Background(), json.RawMessage(qm1h))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Result struct {
			Points []Point `json:"points"`
			Max    float64 `json:"max"`
			Last   float64 `json:"last"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	s := env.Result
	if len(s.Points) > 200 || len(s.Points) == 0 {
		t.Fatalf("points=%d", len(s.Points))
	}
	if s.Max != 999 || s.Last != 999 {
		t.Fatalf("stats %+v", s)
	}
}

func TestTools_OutputsCappedAt4KB(t *testing.T) {
	ts := For(fakeSource{events: 500}, scope)
	out, err := find(t, ts, "get_events").Run(context.Background(), webArg)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 4096 || !json.Valid([]byte(out)) {
		t.Fatalf("len=%d valid=%v", len(out), json.Valid([]byte(out)))
	}
	if !strings.Contains(out, "data") {
		t.Error("not labelled as data")
	}
}

func TestEvents_RedactsMessages(t *testing.T) {
	sc := scope
	sc.RedactEvents = true
	out, _ := find(t, For(fakeSource{events: 2}, sc), "get_events").Run(context.Background(), webArg)
	if strings.Contains(out, "mmmm") || strings.Contains(out, "message") {
		t.Fatalf("message leaked: %s", out)
	}
	if !strings.Contains(out, "BackOff") {
		t.Fatal(out)
	}
	out, _ = find(t, For(fakeSource{events: 1}, scope), "get_events").Run(context.Background(), webArg)
	if !strings.Contains(out, "mmmm") || strings.Contains(out, strings.Repeat("m", 201)) {
		t.Fatalf("unredacted should truncate to 200: %s", out)
	}
}

func call(name, in string) llm.ToolCall {
	return llm.ToolCall{ID: "1", Name: name, Input: json.RawMessage(in)}
}

const proposal = `{"overrides":[` +
	`{"workload":"web","minReplicas":5,"start":"2026-01-01T10:00:00Z","end":"2026-01-01T11:00:00Z"},` +
	`{"workload":"api","minReplicas":2,"end":"2026-01-01T11:00:00Z"}],` +
	`"reason":"r","confidence":0.8,"trustedModel":"hw","episodeRefs":["e1"]}`

func TestParseFinal_ProposalAndNoAction(t *testing.T) {
	p, na, err := ParseFinal(call("propose_scaling", proposal))
	if err != nil || na != nil || p == nil {
		t.Fatalf("%v %v %v", p, na, err)
	}
	if len(p.Overrides) != 2 || p.Overrides[0].MinReplicas != 5 || p.TrustedModel != "hw" ||
		p.EpisodeRefs[0] != "e1" || !p.Overrides[1].Start.IsZero() {
		t.Fatalf("%+v", p)
	}
	p, na, err = ParseFinal(call("no_action", `{"reason":"fine","confidence":0.9}`))
	if err != nil || p != nil || na == nil || na.Reason != "fine" || na.Confidence != 0.9 {
		t.Fatalf("%v %v %v", p, na, err)
	}
}

func TestParseFinal_RejectsMalformed(t *testing.T) {
	cases := map[string]llm.ToolCall{
		"no reason": call("no_action", `{"confidence":0.5}`),
		"conf high": call("no_action", `{"reason":"x","confidence":1.5}`),
		"conf neg":  call("propose_scaling", `{"overrides":[],"reason":"x","confidence":-0.1}`),
		"neg min": call("propose_scaling",
			`{"overrides":[{"workload":"w","minReplicas":-1}],"reason":"x","confidence":0.5}`),
		"end<start": call("propose_scaling", `{"overrides":[{"workload":"w","minReplicas":1,"start":"2026-01-01T11:00:00Z",`+
			`"end":"2026-01-01T10:00:00Z"}],"reason":"x","confidence":0.5}`),
		"bad json":     call("no_action", `{`),
		"bad type":     call("no_action", `{"reason":5,"confidence":0.5}`),
		"unknown tool": call("get_events", `{}`),
	}
	for n, c := range cases {
		if _, _, err := ParseFinal(c); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
}

func TestQueryMetrics_BypassVectors(t *testing.T) {
	tl := find(t, For(fakeSource{points: 3}, scope), "query_metrics")
	cases := []struct {
		q  string
		ok bool
	}{
		{`max_over_time(rate(x[1m])[10m:1m])`, false},
		{`max_over_time(rate(x{namespace="shop"}[1m])[10m:1m])`, true},
		{`x{namespace="shop"} offset 1h`, true},
		{`x{namespace="shop"} offset 48h`, false},
		{`x{namespace="shop"} offset -48h`, false},
		{`x{namespace="shop"} offset 1h and y`, false},
		{`x{namespace="shop"} @ 1000`, false},
		{`x{namespace="shop"} @ start()`, false},
		{`label_replace(x, "a", "b", "c", "d")`, false},
		{`absent(x)`, false},
		{`absent(x{namespace="shop"})`, true},
		{`{__name__=~".+"}`, false},
		{`vector(1)`, true},
		{`x{namespace="shop",namespace=~".*"}`, true},
		{`x{namespace="kube-system",namespace="shop"}`, true},
		{`x{namespace="shop"} + y`, false},
		{`x{namespace="shop"} + y{namespace="shop"}`, true},
		{`max_over_time(x{namespace="shop"}[48h:1m])`, false},
		{`max_over_time(x{namespace="shop"}[1m:1s] offset 48h)`, false},
		{`rate(x{namespace="shop"}[48h])`, false},
	}
	for _, c := range cases {
		in, _ := json.Marshal(map[string]any{"promql": c.q, "range": "10m", "step": "1m"})
		_, err := tl.Run(context.Background(), in)
		if (err == nil) != c.ok {
			t.Errorf("%s: ok=%v err=%v", c.q, c.ok, err)
		}
	}
}

func TestParseFinal_Bounds(t *testing.T) {
	ov := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`{"workload":"w","minReplicas":1},`, n), ",")
	}
	pre := func(n string) string {
		return `{"overrides":[{"workload":"w","minReplicas":` + n + `}],"reason":"x","confidence":0.5}`
	}
	bad := map[string]string{
		"huge replicas": pre(`2000000000`),
		"above max":     pre(`10001`),
		"21 overrides":  `{"overrides":[` + ov(21) + `],"reason":"x","confidence":0.5}`,
		"6 refs": `{"overrides":[` + ov(1) + `],"reason":"x","confidence":0.5,` +
			`"episodeRefs":["a","b","c","d","e","f"]}`,
		"missing conf":   `{"overrides":[` + ov(1) + `],"reason":"x"}`,
		"overflow int32": pre(`99999999999`),
	}
	for n, in := range bad {
		if _, _, err := ParseFinal(call("propose_scaling", in)); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
	if _, _, err := ParseFinal(call("no_action", `{"reason":"x"}`)); err == nil {
		t.Error("no_action missing confidence accepted")
	}
	okIn := `{"overrides":[{"workload":"w","minReplicas":10000}],"reason":"` +
		strings.Repeat("é", 1500) + `","confidence":0}`
	p, _, err := ParseFinal(call("propose_scaling", okIn))
	if err != nil || len([]rune(p.Reason)) != 1000 || p.Confidence != 0 {
		t.Fatalf("%v %v", p, err)
	}
	twenty := `{"overrides":[` + ov(20) + `],"reason":"x","confidence":1}`
	if _, _, err := ParseFinal(call("propose_scaling", twenty)); err != nil {
		t.Errorf("20 overrides rejected: %v", err)
	}
	var s struct {
		Properties struct {
			Overrides struct {
				Items struct {
					Properties struct {
						Min struct{ Maximum float64 } `json:"minReplicas"`
					}
				}
			}
		}
	}
	if err := json.Unmarshal(For(fakeSource{}, scope)[10].Def().InputSchema, &s); err != nil ||
		s.Properties.Overrides.Items.Properties.Min.Maximum != MaxProposedReplicas {
		t.Errorf("schema max: %+v %v", s, err)
	}
}

type bigSource struct{ fakeSource }

func (bigSource) SimilarEpisodes(context.Context, WorkloadRef) ([]EpisodeSummary, error) {
	out := make([]EpisodeSummary, 10)
	for i := range out {
		out[i] = EpisodeSummary{Name: "e", Score: 1, Summary: strings.Repeat("s", 1000)}
	}
	return out, nil
}

func TestTools_CapQueryMetricsAndSimilarEpisodes(t *testing.T) {
	ts := For(bigSource{fakeSource{points: 5000}}, scope)
	out, err := find(t, ts, "query_metrics").Run(context.Background(),
		json.RawMessage(`{"promql":"x{namespace=\"shop\"}","range":"24h","step":"15s"}`))
	if err != nil || len(out) > 4096 || !json.Valid([]byte(out)) {
		t.Fatalf("metrics len=%d err=%v", len(out), err)
	}
	out, err = find(t, ts, "find_similar_episodes").Run(context.Background(), json.RawMessage(`{}`))
	if err != nil || len(out) > 4096 || !json.Valid([]byte(out)) {
		t.Fatalf("episodes len=%d err=%v", len(out), err)
	}
}

const (
	nameCompare     = "compare_forecasts"
	nameGetForecast = "get_forecast"
)

type trackedSource struct{ fakeSource }

func (trackedSource) Forecasts(context.Context, WorkloadRef) (ForecastSet, error) {
	return ForecastSet{Models: []ModelForecast{{
		Name: "hw", Peak: 10, SMAPE: 0.123, Coverage: 0.9, Points: []ForecastPoint{{T: 1, Value: 2}},
	}}}, nil
}

func TestForecastTools_OmitTrackRecords(t *testing.T) {
	for _, tc := range []struct {
		tool, desc string
		omit       bool
	}{
		{nameCompare, "sMAPE", false}, {nameCompare, "sMAPE", true},
		{nameGetForecast, "", false}, {nameGetForecast, "", true},
	} {
		sc := scope
		sc.OmitTrackRecords = tc.omit
		tl := find(t, For(trackedSource{}, sc), tc.tool)
		out, err := tl.Run(context.Background(), webArg)
		if err != nil {
			t.Fatal(err)
		}
		hasTrack := strings.Contains(out, `"smape"`) || strings.Contains(out, `"coverage"`)
		if hasTrack == tc.omit {
			t.Errorf("%s omit=%v: track record present = %v: %s", tc.tool, tc.omit, hasTrack, out)
		}
		if !strings.Contains(out, `"peak":10`) || !strings.Contains(out, `"name":"hw"`) {
			t.Errorf("%s omit=%v: forecast fields missing: %s", tc.tool, tc.omit, out)
		}
		if tc.desc != "" && strings.Contains(tl.Def().Description, tc.desc) == tc.omit {
			t.Errorf("%s omit=%v: description %q", tc.tool, tc.omit, tl.Def().Description)
		}
	}
}

// With the zero Scope the tool definitions and the forecast tools' output are identical to
// what the code produced before the ablation hooks existed (testdata/zero_value_golden.json was
// captured from origin/main before them).
func TestZeroScopeMatchesPreAblationGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/zero_value_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Defs             []json.RawMessage `json:"defs"`
		GetForecast      string            `json:"get_forecast"`
		CompareForecasts string            `json:"compare_forecasts"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	ts := For(nil, Scope{})
	if len(ts) != len(golden.Defs) {
		t.Fatalf("%d tools, golden has %d", len(ts), len(golden.Defs))
	}
	for i, x := range ts {
		b, _ := json.Marshal(x.Def())
		var got, want any
		_ = json.Unmarshal(b, &got)
		_ = json.Unmarshal(golden.Defs[i], &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("tool %d (%s) changed:\n got %s\nwant %s", i, x.Def().Name, b, golden.Defs[i])
		}
	}
	outputs := map[string]string{nameGetForecast: golden.GetForecast, nameCompare: golden.CompareForecasts}
	for name, want := range outputs {
		out, err := find(t, For(trackedSource{}, scope), name).Run(context.Background(), webArg)
		if err != nil || out != want {
			t.Errorf("%s output changed (err %v):\n got %s\nwant %s", name, err, out, want)
		}
	}
}

// untracked must stay ModelForecast minus the track record, field for field and tag for tag.
func TestUntrackedMirrorsModelForecast(t *testing.T) {
	full, ut := reflect.TypeFor[ModelForecast](), reflect.TypeFor[untracked]()
	want := map[string]string{}
	for f := range full.Fields() {
		if f.Name != "SMAPE" && f.Name != "Coverage" {
			want[f.Name] = f.Type.String() + "|" + string(f.Tag)
		}
	}
	got := map[string]string{}
	for f := range ut.Fields() {
		got[f.Name] = f.Type.String() + "|" + string(f.Tag)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("untracked drifted from ModelForecast:\n got %v\nwant %v", got, want)
	}
}

func TestParseFinalWith_IgnoresEpisodeRefs(t *testing.T) {
	p, _, err := ParseFinalWith(call("propose_scaling", proposal), true)
	if err != nil || p == nil || len(p.EpisodeRefs) != 0 {
		t.Fatalf("refs must be dropped: %+v %v", p, err)
	}
	// Too many refs would be rejected normally, but not when the field is ignored.
	many := strings.Replace(proposal, `["e1"]`, `["1","2","3","4","5","6"]`, 1)
	if _, _, err := ParseFinal(call("propose_scaling", many)); err == nil {
		t.Fatal("six refs must be rejected by default")
	}
	p, _, err = ParseFinalWith(call("propose_scaling", many), true)
	if err != nil || p == nil || len(p.EpisodeRefs) != 0 {
		t.Fatalf("ablated parse: %+v %v", p, err)
	}
}
