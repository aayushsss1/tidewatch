package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aayushsss1/tidewatch/pkg/llm"
	"github.com/aayushsss1/tidewatch/sim/baselines"
	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/harness"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

const apiName = "api"

const (
	cfgHPA, cfgAgent = baselines.NameHPA, baselines.NameTWAgent
	profMatched      = string(harness.GuardrailsMatched)
	idFlash          = "grp/a-flash"
	leadName         = "frontend"
	testKey          = "sk-test"
)

const testScenario = `
name: t
seed: 10
trace: {type: "synthetic:diurnal", base: 10, amp: 10}
start: 2h
duration: 1h
history: 2h
workloads:
  - {name: frontend, capacity: 10, startupDelay: 30s}
  - {name: api, capacity: 10, startupDelay: 30s, lag: 1m}
`

// fixture writes a matrix with two scenarios under .../scenarios/ and returns its path.
func fixture(t *testing.T, repeats string) string {
	t.Helper()
	root := t.TempDir()
	sdir := filepath.Join(root, "scenarios", "grp")
	mdir := filepath.Join(root, "matrices")
	for _, d := range []string{sdir, mdir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"a-flash", "b-control"} {
		if err := os.WriteFile(filepath.Join(sdir, n+".yaml"), []byte(testScenario), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := "scenarios: [../scenarios/grp/*.yaml]\nconfigs: [hpa, regex-rule, tidewatch-agent]\n" + repeats
	p := filepath.Join(mdir, "m.yaml")
	if err := os.WriteFile(p, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fakeRC(t *testing.T, matrix string, calls *[]plannedRun) runConfig {
	t.Helper()
	return runConfig{
		Matrix: matrix, Out: filepath.Join(t.TempDir(), "out"), Provider: providerScripted, Model: defaultModel,
		Guardrails: profMatched,
		load:       func(string) (*scenario.Scenario, error) { return scenario.Parse([]byte(testScenario), t.TempDir()) },
		exec: func(_ context.Context, _ *scenario.Scenario, p plannedRun, _ int64) (harness.Result, error) {
			*calls = append(*calls, p)
			return harness.Result{
				PerWorkload: map[string]cluster.Metrics{
					leadName: {BreachMinutes: 3, OverprovRM: 5, SafetyViolation: 0, ScaleEvents: 2},
					apiName:  {BreachMinutes: 1},
				},
				Investigations: 2, LLMCalls: 5, InputTokens: 1_000_000, OutputTokens: 200_000, SkippedSteps: 0,
			}, nil
		},
	}
}

func readCSV(t *testing.T, dir string) [][]string {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "results.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestPlan(t *testing.T) {
	mf := fixture(t, "repeats: {tidewatch-agent: 5}\n")
	m, err := loadMatrix(mf)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := plan(m, planOptions{MatrixFile: mf, Guardrails: profMatched})
	if err != nil {
		t.Fatal(err)
	}
	// 2 scenarios x (hpa 1 + regex-rule 1 + agent 5)
	if len(runs) != 14 {
		t.Fatalf("%d runs, want 14", len(runs))
	}
	if runs[0].ScenarioID != idFlash || runs[0].Guardrails != noGuardrails {
		t.Errorf("first run = %+v", runs[0])
	}
	both, _ := plan(m, planOptions{MatrixFile: mf, Guardrails: "both"})
	// hpa has no profile; regex-rule and agent run under both.
	if want := 2 * (1 + 2*1 + 2*5); len(both) != want {
		t.Errorf("both: %d runs, want %d", len(both), want)
	}
	only, _ := plan(m, planOptions{MatrixFile: mf, Only: "grp/a-*", Configs: []string{cfgHPA}})
	if len(only) != 1 || only[0].ScenarioID != idFlash || only[0].Config != "hpa" {
		t.Errorf("only = %+v", only)
	}
	rep, _ := plan(m, planOptions{MatrixFile: mf, Repeats: 2, Configs: []string{cfgAgent}})
	if len(rep) != 4 {
		t.Errorf("--repeats 2: %d runs, want 4", len(rep))
	}
	if _, err := plan(m, planOptions{MatrixFile: mf, Guardrails: "loose"}); err == nil {
		t.Error("bad guardrails must fail")
	}
}

func TestRunWritesRowsAndResumes(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Configs = []string{cfgHPA, cfgAgent}
	var out bytes.Buffer
	if err := execute(context.Background(), rc, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 {
		t.Fatalf("%d runs, want 4", len(calls))
	}
	rows := readCSV(t, rc.Out)
	if len(rows) != 1+4*2 { // 2 workload rows per run
		t.Fatalf("%d csv rows, want 9", len(rows))
	}
	if strings.Join(rows[0], ",") != strings.Join(csvHeader, ",") {
		t.Errorf("header = %v", rows[0])
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	// Row 1: hpa, lead workload; row 3 or so: agent. Check the agent's lead row.
	var lead, second []string
	for _, r := range rows[1:] {
		if r[col["config"]] == cfgAgent && r[col["scenario"]] == idFlash {
			if r[col["workload"]] == leadName {
				lead = r
			} else {
				second = r
			}
		}
	}
	if lead[col["model"]] != scriptedModel || lead[col["guardrails"]] != "matched" || lead[col["seed"]] != "10" {
		t.Errorf("lead row = %v", lead)
	}
	if lead[col["breach_min"]] != "3" || lead[col["investigations"]] != "2" || lead[col["input_tokens"]] != "1000000" {
		t.Errorf("lead metrics = %v", lead)
	}
	if second[col["investigations"]] != "0" || second[col["breach_min"]] != "1" {
		t.Errorf("run-level columns must be on the first row only: %v", second)
	}
	if !strings.Contains(out.String(), "[1/4]") || !strings.Contains(out.String(), "done: 4 runs") {
		t.Errorf("progress output:\n%s", out.String())
	}

	// Without --resume an existing result is an error; with it nothing reruns.
	calls = nil
	if err := execute(context.Background(), rc, &out); err == nil {
		t.Error("existing results without --resume must fail")
	}
	rc.Resume = true
	if err := execute(context.Background(), rc, &out); err != nil || len(calls) != 0 {
		t.Fatalf("resume reran %d runs (err %v)", len(calls), err)
	}
	// A widened config set only runs the new cells.
	rc.Configs = nil
	if err := execute(context.Background(), rc, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0].Config != "regex-rule" {
		t.Errorf("resume ran %+v, want the 2 regex-rule runs", calls)
	}
}

func TestRunMaxUSD(t *testing.T) {
	mf := fixture(t, "repeats: {tidewatch-agent: 5}\n")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model, rc.key = providerAnthropic, defaultModel, testKey
	rc.Configs, rc.MaxUSD = []string{cfgAgent}, 0.25
	var out bytes.Buffer
	if err := execute(context.Background(), rc, &out); err != nil {
		t.Fatal(err)
	}
	// Each run: 1M in x $0.10 + 0.2M out x $0.50 = $0.20. After run 1, spent + mean = $0.40 >= 0.25.
	if len(calls) != 1 {
		t.Fatalf("%d runs, want 1 before the cap", len(calls))
	}
	if o := out.String(); !strings.Contains(o, "stopped: estimated spend") || !strings.Contains(o, "before run 2 of 10") {
		t.Errorf("output:\n%s", out.String())
	}
	rows := readCSV(t, rc.Out)
	if rows[1][col(rows, "model")] != defaultModel {
		t.Errorf("model column = %q", rows[1][col(rows, "model")])
	}
	if got := rows[1][col(rows, "usd")]; got != "0.200000" {
		t.Errorf("usd = %q", got)
	}
	// The spend of earlier sessions counts on resume.
	calls = nil
	rc.Resume = true
	if err := execute(context.Background(), rc, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Errorf("resume over the cap ran %d runs", len(calls))
	}
}

func col(rows [][]string, name string) int {
	for i, h := range rows[0] {
		if h == name {
			return i
		}
	}
	return -1
}

func TestAnthropicAgentRunNeedsSpendCap(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model, rc.key = providerAnthropic, defaultModel, testKey
	err := execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--max-usd 5") {
		t.Fatalf("err = %v, want a message suggesting --max-usd 5", err)
	}
	if len(calls) != 0 {
		t.Error("must refuse before running anything")
	}
	// Plans without an agent run, and the scripted provider, need no cap.
	rc.Configs = []string{cfgHPA}
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatalf("non-agent plan: %v", err)
	}
	rc.Configs, rc.Provider, rc.Out = nil, providerScripted, filepath.Join(t.TempDir(), "o")
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatalf("scripted: %v", err)
	}
}

func TestAgentNeedsKey(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.key, rc.MaxUSD = providerAnthropic, "", 5
	err := execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), keyEnv) {
		t.Fatalf("err = %v, want a message naming %s", err, keyEnv)
	}
	if len(calls) != 0 {
		t.Error("must fail before running anything")
	}
	// Non-agent configs need no key.
	rc.Configs = []string{cfgHPA, "regex-rule"}
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatalf("non-agent run: %v", err)
	}
	// The key never appears in an error.
	rc.key, rc.Model, rc.Configs, rc.MaxUSD = "sk-secret-value", "no-such-model", nil, 5
	rc.Out = filepath.Join(t.TempDir(), "o")
	err = execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "sk-secret-value") {
		t.Fatalf("err = %v", err)
	}
}

func TestUSD(t *testing.T) {
	for model, want := range map[string]float64{
		defaultModel: 0.6, "claude-sonnet-5-5": 12, "claude-opus-5-5": 24,
	} {
		if got, ok := usd(model, tokens{in: 1_000_000, out: 1_000_000}, tokens{}); !ok || got != want {
			t.Errorf("%s: %v %v, want %v", model, got, ok, want)
		}
	}
	if _, ok := usd("x", tokens{in: 1, out: 1}, tokens{}); ok {
		t.Error("unknown model must report !ok")
	}
}

func TestUSDLongPromptTier(t *testing.T) {
	// 1M in / 1M out in total, of which 400K in / 100K out came from calls over 100K tokens.
	got, ok := usd(defaultModel, tokens{in: 1_000_000, out: 1_000_000}, tokens{in: 400_000, out: 100_000})
	want := (0.6e6*0.10 + 0.9e6*0.50 + 0.4e6*0.50 + 0.1e6*2.50) / 1e6
	if !ok || math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v, want %v", got, want)
	}
	// A model without a long tier ignores the split.
	if a, _ := usd("claude-sonnet-5-5", tokens{in: 1e6, out: 1e6}, tokens{in: 5e5, out: 5e5}); a != 12 {
		t.Fatalf("sonnet = %v", a)
	}
}

func TestUSDCachePricing(t *testing.T) {
	// Haiku short tier: input 0.10; reads cost 0.1x of that, writes 1.25x.
	got, ok := usd(defaultModel, tokens{cacheRead: 1_000_000, cacheWrite: 1_000_000}, tokens{})
	if want := 0.10*0.1 + 0.10*1.25; !ok || math.Abs(got-want) > 1e-9 {
		t.Fatalf("short tier = %v, want %v", got, want)
	}
	// Cached tokens of long calls use the long tier's input price (0.50).
	all := tokens{in: 200_000, cacheRead: 1_000_000, cacheWrite: 100_000}
	long := tokens{in: 150_000, cacheRead: 600_000, cacheWrite: 100_000}
	got, _ = usd(defaultModel, all, long)
	want := (50_000*0.10 + 400_000*0.10*0.1 + 150_000*0.50 + 600_000*0.50*0.1 + 100_000*0.50*1.25) / 1e6
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("long tier = %v, want %v", got, want)
	}
}

func TestResultCostCountsCache(t *testing.T) {
	res := harness.Result{InputTokens: 1e6, OutputTokens: 1e6, CacheReadTokens: 1e6, CacheWriteTokens: 1e6}
	rc := &runConfig{Provider: providerAnthropic}
	if got, want := rc.resultCost(defaultModel, res), 0.6+0.01+0.125; math.Abs(got-want) > 1e-9 {
		t.Errorf("anthropic cost = %v, want %v", got, want)
	}
	rc = &runConfig{Provider: providerOpenAI, PriceIn: 1, PriceOut: 2}
	if got, want := rc.resultCost("m", res), 1+2+0.1+1.25; math.Abs(got-want) > 1e-9 {
		t.Errorf("openai cost = %v, want %v", got, want)
	}
}

func TestMigrateResultsAddsCacheColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.csv")
	old := csvHeader[:len(csvHeader)-2]
	row := make([]string, len(old))
	row[0], row[1], row[2], row[3], row[5] = "s", "c", "g", "0", "m"
	var buf bytes.Buffer
	if err := csv.NewWriter(&buf).WriteAll([][]string{old, row}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := migrateResults(path); err != nil {
		t.Fatal(err)
	}
	p, err := readPrior(path, filepath.Join(t.TempDir(), "failed.csv"))
	if err != nil || !p.done["s|c|g|0|m"] {
		t.Fatalf("prior = %+v err = %v", p, err)
	}
	if err := migrateResults(path); err != nil { // already current: no-op
		t.Fatal(err)
	}
}

func TestScenarioID(t *testing.T) {
	for in, want := range map[string]string{
		"/r/sim/scenarios/headline/w1-flash-3x.yaml": "headline/w1-flash-3x",
		"sim/scenarios/example-flash.yaml":           "example-flash",
		"other/x.yaml":                               "x",
	} {
		if got := scenarioID(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestScriptedProvider(t *testing.T) {
	brief := "Incident x (policy a/b). Investigate.\n" +
		"- frontend-deploy: replicas 6 (ready 6, max 10), load 12; triggers: ContextDue(sale)\n" +
		"- api-deploy: replicas 3 (ready 3, max 40), load 4\n"
	resp, err := scriptedProvider{}.Turn(context.Background(), llm.TurnRequest{Messages: []llm.Message{{Text: brief}}})
	if err != nil {
		t.Fatal(err)
	}
	tc := resp.Message.ToolCall
	if tc.Name != "propose_scaling" || !strings.Contains(string(tc.Input), `"workload":"frontend-deploy"`) ||
		!strings.Contains(string(tc.Input), `"minReplicas":10`) || strings.Contains(string(tc.Input), "api-deploy") {
		t.Errorf("call = %s %s", tc.Name, tc.Input)
	}
	resp, _ = scriptedProvider{}.Turn(context.Background(), llm.TurnRequest{Messages: []llm.Message{{Text: "nothing"}}})
	if resp.Message.ToolCall.Name != "no_action" {
		t.Errorf("call = %s", resp.Message.ToolCall.Name)
	}
}

// TestCommittedMatrices checks the shipped matrices plan the expected runs and that the
// synthetic (CI) scenarios load. The headline scenarios need the Azure cache, so they are
// only planned here, not loaded.
func TestCommittedMatrices(t *testing.T) {
	smoke := filepath.Join("..", "..", "sim", "matrices", "smoke.yaml")
	m, err := loadMatrix(smoke)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := plan(m, planOptions{MatrixFile: smoke, Guardrails: profMatched})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 16 {
		t.Errorf("smoke: %d runs, want 2 scenarios x 8 configs", len(runs))
	}
	for _, p := range runs[:1] {
		if _, err := scenario.Load(p.Path); err != nil {
			t.Errorf("%s: %v", p.ScenarioID, err)
		}
	}
	for _, p := range runs {
		if p.Config == cfgAgent && p.Repeat != 0 {
			t.Errorf("smoke runs the agent once, got repeat %d", p.Repeat)
		}
	}

	head := filepath.Join("..", "..", "sim", "matrices", "headline.yaml")
	hm, err := loadMatrix(head)
	if err != nil {
		t.Fatal(err)
	}
	hr, err := plan(hm, planOptions{MatrixFile: head, Guardrails: profMatched})
	if err != nil {
		t.Fatal(err)
	}
	scenarios, agent := map[string]bool{}, 0
	for _, p := range hr {
		scenarios[p.ScenarioID] = true
		if p.Config == cfgAgent {
			agent++
		}
	}
	checkAblationsMatrix(t)
	// 6 workloads x (4 scenario kinds + 2 slow-start variants) + 2 B scenarios; 7 configs, the agent x5.
	if len(scenarios) != 38 || agent != 38*5 || len(hr) != 38*(6+5) {
		t.Errorf("headline: %d scenarios, %d agent runs, %d runs", len(scenarios), agent, len(hr))
	}
}

func TestSeedIsConstantAcrossRepeatsAndLeadColumn(t *testing.T) {
	mf := fixture(t, "repeats: {tidewatch-agent: 3}\n")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Configs = []string{cfgHPA, cfgAgent}
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	rows := readCSV(t, rc.Out)
	leads := 0
	for _, r := range rows[1:] {
		if r[col(rows, "seed")] != "10" {
			t.Errorf("seed = %s, want the scenario seed 10 for every config and repeat: %v", r[4], r)
		}
		if r[col(rows, "config")] == cfgHPA && r[col(rows, "guardrails")] != "n/a" {
			t.Errorf("controller guardrails = %q, want n/a", r[2])
		}
		if r[col(rows, "lead")] == "true" {
			leads++
			if r[col(rows, "workload")] != leadName {
				t.Errorf("lead row is %s", r[6])
			}
		}
	}
	if leads != 2*(1+3) {
		t.Errorf("%d lead rows, want one per run (8)", leads)
	}
}

func TestFailedRunCountsTokensAndIsReported(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.key, rc.MaxUSD = providerAnthropic, testKey, 100
	rc.Configs = []string{cfgAgent}
	ok := rc.exec
	rc.exec = func(ctx context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error) {
		res, _ := ok(ctx, sc, p, seed)
		if p.ScenarioID == idFlash {
			return res, errors.New("boom")
		}
		return res, nil
	}
	var out bytes.Buffer
	err := execute(context.Background(), rc, &out)
	if err == nil || !strings.Contains(err.Error(), "1 runs failed") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "failed: boom (usd=$0.2000)") {
		t.Errorf("output:\n%s", out.String())
	}
	if rows := readCSV(t, rc.Out); len(rows) != 1+2 {
		t.Errorf("results rows = %d, want header + the good run's 2 rows", len(rows))
	}
	p, err := readPrior(filepath.Join(rc.Out, "results.csv"), filepath.Join(rc.Out, "failed.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if p.spent < 0.399 || p.spent > 0.401 || p.agentRuns != 2 || len(p.done) != 1 {
		t.Errorf("prior = %+v, want spend 0.40 (failed run's tokens included), 2 agent runs, 1 done", p)
	}
}

func TestInterruptedRunRecordsSpend(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.key, rc.MaxUSD = providerAnthropic, testKey, 100
	rc.Configs = []string{cfgAgent}
	ctx, cancel := context.WithCancel(context.Background())
	ok := rc.exec
	rc.exec = func(c context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error) {
		res, _ := ok(c, sc, p, seed)
		cancel()
		return res, context.Canceled
	}
	if err := execute(ctx, rc, &bytes.Buffer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	p, err := readPrior(filepath.Join(rc.Out, "results.csv"), filepath.Join(rc.Out, "failed.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if p.spent < 0.199 || p.spent > 0.201 || p.agentRuns != 1 || len(p.done) != 0 {
		t.Errorf("prior = %+v, want the interrupted run's $0.20 and 1 agent run, none done", p)
	}
}

func TestResumeKeyIncludesModel(t *testing.T) {
	a := plannedRun{ScenarioID: "s", Config: cfgAgent, Guardrails: profMatched, Model: defaultModel}
	b := a
	b.Model = "claude-sonnet-5-5"
	if a.key() == b.key() {
		t.Fatal("different models must not share a resume key")
	}
}

func TestOpenAIFreeLocalRunNeedsNoCapOrKey(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model, rc.BaseURL = providerOpenAI, "qwen3:32b", "http://localhost:11434/v1"
	rc.Configs = []string{cfgAgent}
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatalf("price 0 run: %v", err)
	}
	if len(calls) == 0 {
		t.Fatal("no runs")
	}
	rows := readCSV(t, rc.Out)
	if got := rows[1][col(rows, "model")]; got != "qwen3:32b" {
		t.Errorf("model column = %q", got)
	}
	if got := rows[1][col(rows, "usd")]; got != "0.000000" {
		t.Errorf("usd = %q", got)
	}
}

func TestOpenAIPricedRunNeedsCapAndCountsSpend(t *testing.T) {
	mf := fixture(t, "repeats: {tidewatch-agent: 5}\n")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model, rc.PriceIn, rc.PriceOut = providerOpenAI, "gpt-x", 1, 2
	rc.BaseURL = "https://api.openai.com/v1"
	rc.Configs = []string{cfgAgent}
	err := execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--max-usd") || len(calls) != 0 {
		t.Fatalf("err = %v, calls = %d", err, len(calls))
	}
	// Each run: 1M x $1 + 0.2M x $2 = $1.40; the second would reach the $2 cap.
	rc.MaxUSD = 2
	if err := execute(context.Background(), rc, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("%d runs, want 1 before the cap", len(calls))
	}
	rows := readCSV(t, rc.Out)
	if got := rows[1][col(rows, "usd")]; got != "1.400000" {
		t.Errorf("usd = %q", got)
	}
	if got := rows[1][col(rows, "model")]; got != "gpt-x" {
		t.Errorf("model column = %q", got)
	}
}

// checkAblationsMatrix plans the ablation matrix: 26 scenarios, 3 repeats for each of the 5
// agent configs.
func checkAblationsMatrix(t *testing.T) {
	t.Helper()
	f := filepath.Join("..", "..", "sim", "matrices", "ablations.yaml")
	m, err := loadMatrix(f)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := plan(m, planOptions{MatrixFile: f, Guardrails: profMatched})
	if err != nil {
		t.Fatal(err)
	}
	scenarios, agentRuns := map[string]bool{}, 0
	for _, p := range runs {
		scenarios[p.ScenarioID] = true
		if baselines.IsAgent(p.Config) {
			agentRuns++
		}
	}
	if len(scenarios) != 26 || agentRuns != 26*5*3 || len(runs) != 26*(2+5*3) {
		t.Errorf("ablations: %d scenarios, %d agent runs, %d runs", len(scenarios), agentRuns, len(runs))
	}
}

func TestPlan_AblationConfigsAndNoneProfile(t *testing.T) {
	mf := fixture(t, "")
	m, err := loadMatrix(mf)
	if err != nil {
		t.Fatal(err)
	}
	m.Configs = []string{cfgHPA, baselines.NameTWAgentNoNotes}
	m.Repeats = map[string]int{baselines.NameTWAgentNoNotes: 2}
	runs, err := plan(m, planOptions{MatrixFile: mf, Guardrails: "none"})
	if err != nil {
		t.Fatal(err)
	}
	// 2 scenarios x (hpa 1 + ablation 2): the ablation takes a profile and repeats, hpa does not.
	if len(runs) != 6 {
		t.Fatalf("%d runs, want 6", len(runs))
	}
	for _, p := range runs {
		want := string(harness.GuardrailsNone)
		if p.Config == cfgHPA {
			want = noGuardrails
		}
		if p.Guardrails != want {
			t.Errorf("%s guardrails = %q, want %q", p.Config, p.Guardrails, want)
		}
	}
	if rep, _ := plan(m, planOptions{MatrixFile: mf, Repeats: 4, Guardrails: "none"}); len(rep) != 2*(1+4) {
		t.Errorf("--repeats applies to every agent config: %d runs", len(rep))
	}
	if _, err := plan(m, planOptions{MatrixFile: mf, Guardrails: "both"}); err != nil {
		t.Errorf("both must keep working: %v", err)
	}
}

func TestRowsForLeadColumns(t *testing.T) {
	sc, err := scenario.Parse([]byte(testScenario), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res := harness.Result{
		PerWorkload:     map[string]cluster.Metrics{leadName: {}, apiName: {}},
		CacheReadTokens: 300, CacheWriteTokens: 40,
		Lead: map[string]harness.LeadTimes{
			leadName: {Prescale: -90 * time.Second, HasPrescale: true, Override: 20 * time.Minute, HasOverride: true},
			apiName:  {Prescale: 5 * time.Minute, HasPrescale: true},
		},
	}
	rows := rowsFor(sc, plannedRun{ScenarioID: idFlash, Config: cfgAgent, Guardrails: profMatched}, 1, res, 0, 0)
	if len(rows) != 2 || len(rows[0]) != len(csvHeader) {
		t.Fatalf("rows = %v", rows)
	}
	pi, oi := slices.Index(csvHeader, "prescale_lead_s"), slices.Index(csvHeader, "override_lead_s")
	if pi != len(csvHeader)-4 || oi != len(csvHeader)-3 {
		t.Fatalf("lead columns must precede the cache columns: %d %d", pi, oi)
	}
	if csvHeader[len(csvHeader)-2] != "cache_read_tokens" || csvHeader[len(csvHeader)-1] != "cache_write_tokens" {
		t.Fatalf("cache columns must be appended last: %v", csvHeader)
	}
	ci, wi := slices.Index(csvHeader, "cache_read_tokens"), slices.Index(csvHeader, "cache_write_tokens")
	if rows[0][ci] != "300" || rows[0][wi] != "40" || rows[1][ci] != "0" || rows[1][wi] != "0" {
		t.Errorf("cache columns: lead %v, other %v", rows[0][ci:], rows[1][ci:])
	}
	byWorkload := map[string][]string{}
	for _, r := range rows {
		byWorkload[r[6]] = r
	}
	if r := byWorkload[leadName]; r[pi] != "-90" || r[oi] != "1200" {
		t.Errorf("lead row lead columns = %q %q", r[pi], r[oi])
	}
	if r := byWorkload[apiName]; r[pi] != "300" || r[oi] != "" {
		t.Errorf("api row lead columns = %q %q: undefined must be empty", r[pi], r[oi])
	}
	res.Lead = nil
	hpaRun := plannedRun{ScenarioID: idFlash, Config: cfgHPA, Guardrails: noGuardrails}
	for _, r := range rowsFor(sc, hpaRun, 1, res, 0, 0) {
		if r[pi] != "" || r[oi] != "" {
			t.Errorf("no event: lead columns must be empty, got %q %q", r[pi], r[oi])
		}
	}
}

func TestOpenAIProviderCannotSilentlyHitThePaidAPI(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model = providerOpenAI, "gpt-y"
	rc.Configs = []string{cfgAgent}

	// No --base-url: refuse instead of defaulting to api.openai.com with no cap.
	err := execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--base-url") || len(calls) != 0 {
		t.Fatalf("empty base URL: err = %v, calls = %d", err, len(calls))
	}
	// Spelled out, the paid API still needs prices so --max-usd can count spend.
	rc.BaseURL = "https://api.openai.com/v1"
	err = execute(context.Background(), rc, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--price-in") || len(calls) != 0 {
		t.Fatalf("paid host without prices: err = %v, calls = %d", err, len(calls))
	}
}

func TestIsLocalHost(t *testing.T) {
	for h, want := range map[string]bool{
		"localhost": true, "127.0.0.1": true, "10.1.2.3": true, "ollama": true, "ollama.ollama.svc": true,
		"api.openai.com": false, "API.OpenAI.com": false, "api.openai.com.": false,
		"example.com": false, "8.8.8.8": false,
	} {
		if got := isLocalHost(h); got != want {
			t.Errorf("isLocalHost(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestOpenAIPaidHostSpellingsNeedPrices(t *testing.T) {
	mf := fixture(t, "")
	var calls []plannedRun
	rc := fakeRC(t, mf, &calls)
	rc.Provider, rc.Model = providerOpenAI, "gpt-y"
	rc.Configs = []string{cfgAgent}
	urls := []string{"https://api.openai.com./v1", "https://API.OPENAI.COM:443/v1", "https://llm.example.com/v1"}
	for _, u := range urls {
		rc.BaseURL = u
		err := execute(context.Background(), rc, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "--price-in") || len(calls) != 0 {
			t.Errorf("%s: err = %v, calls = %d", u, err, len(calls))
		}
	}
}
