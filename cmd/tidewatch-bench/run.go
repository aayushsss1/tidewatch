package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aayushsss1/tidewatch/pkg/llm"
	"github.com/aayushsss1/tidewatch/pkg/llm/anthropic"
	"github.com/aayushsss1/tidewatch/pkg/llm/openai"
	"github.com/aayushsss1/tidewatch/sim/baselines"
	"github.com/aayushsss1/tidewatch/sim/harness"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

// Joining results.csv rows.
//
// seed is the scenario's seed, constant across configs and repeats: every run of a scenario
// uses the same startup-delay stream, so runs are paired. To compare two configs, join on
// (scenario, seed); Tidewatch-mode configs (regex-rule, tidewatch-*) also join on guardrails,
// controller baselines have guardrails "n/a". repeat only indexes the agent's repeats (LLM
// sampling is the only thing that varies); other configs run once, at repeat 0.
//
// Run-level columns (skipped_steps, investigations, llm_calls, input_tokens, output_tokens,
// usd, wall_seconds) are written on the lead (first) workload's row only, where lead is true,
// and are 0 on the other rows, so summing a column over a run's rows gives the run total.

const (
	providerAnthropic = "anthropic"
	providerOpenAI    = "openai"
	providerScripted  = "scripted"
	defaultModel      = "claude-haiku-5-5"
	keyEnv            = "ANTHROPIC_API_KEY"
	openaiKeyEnv      = "OPENAI_API_KEY" // optional: local servers need none
)

// csvHeader is the results.csv schema: one row per (run x workload). The run-level columns
// (skipped_steps through wall_seconds) are written on the lead workload's row only (lead =
// true) and are 0 on the others, so summing a column over a run's rows gives the run total.
// prescale_lead_s and override_lead_s are per workload and empty when undefined (see
// harness.ComputeLead); they were appended after the first schema, and the report reads
// CSVs without them. cache_read_tokens and cache_write_tokens (lead row only, like the other
// token columns) were appended after those: prompt tokens served from or written to the
// provider's cache, which input_tokens excludes. migrateResults adds them to an older
// results.csv so --resume keeps working.
var csvHeader = []string{
	"scenario", "config", "guardrails", "repeat", "seed", "model", "workload",
	"breach_min", "overprov_rm", "underprov_rm", "scale_events", "lift_rm", "safety_violations", "skipped_steps",
	"investigations", "llm_calls", "input_tokens", "output_tokens", "usd", "wall_seconds", "lead",
	"prescale_lead_s", "override_lead_s",
	"cache_read_tokens", "cache_write_tokens",
}

// executor runs one planned run. The default one drives the real harness.
type executor func(ctx context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error)

// runConfig is the parsed `run` command.
type runConfig struct {
	Matrix, Out, Provider, Model, Only string
	Configs                            []string
	Repeats                            int
	Resume                             bool
	Timeline                           bool // write <out>/timelines/*.csv, one per run x workload
	MaxUSD                             float64
	Guardrails                         string
	BaseURL                            string  // openai provider: API root (empty = api.openai.com)
	PriceIn, PriceOut                  float64 // openai provider: USD per million tokens (0 = free)

	// Test seams.
	load func(path string) (*scenario.Scenario, error)
	exec executor
	key  string // API key, read from the environment
}

func runCmd(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var rc runConfig
	var cfgs string
	fs.StringVar(&rc.Matrix, "matrix", "", "matrix YAML file (required)")
	fs.StringVar(&rc.Out, "out", "", "output directory (required)")
	fs.StringVar(&rc.Provider, "provider", providerAnthropic,
		"anthropic, openai (any OpenAI-compatible server) or scripted")
	fs.StringVar(&rc.Model, "model", defaultModel, "model for the agent config")
	fs.IntVar(&rc.Repeats, "repeats", 0, "override the agent config's repeat count")
	fs.StringVar(&rc.Only, "only", "", "run only scenarios matching this glob (scenario ID or ID/config)")
	fs.StringVar(&cfgs, "config", "", "run only these configs (comma separated)")
	fs.BoolVar(&rc.Timeline, "timeline", false, "write per-step timeline CSVs to <out>/timelines")
	fs.BoolVar(&rc.Resume, "resume", false, "skip runs already present in results.csv")
	fs.Float64Var(&rc.MaxUSD, "max-usd", 0, "stop before a run once the estimated spend exceeds this (0 = no limit)")
	fs.StringVar(&rc.BaseURL, "base-url", "", "API base URL for --provider openai, e.g. http://localhost:11434/v1")
	fs.Float64Var(&rc.PriceIn, "price-in", 0, "--provider openai: USD per million input tokens, for spend accounting")
	fs.Float64Var(&rc.PriceOut, "price-out", 0, "--provider openai: USD per million output tokens, for spend accounting")
	fs.StringVar(&rc.Guardrails, "guardrails", "matched",
		"matched, default, none (no guardrails) or both (matched and default)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if rc.Matrix == "" || rc.Out == "" {
		return errors.New("run: --matrix and --out are required")
	}
	if cfgs != "" {
		rc.Configs = strings.Split(cfgs, ",")
	}
	rc.key = os.Getenv(keyEnv)
	if rc.Provider == providerOpenAI {
		rc.key = os.Getenv(openaiKeyEnv)
	}
	defer func() { _ = harness.Shutdown() }()
	return execute(ctx, rc, stdout)
}

// provider builds the LLM provider for the agent config.
func (rc *runConfig) provider() (llm.Provider, error) {
	switch rc.Provider {
	case providerScripted:
		return scriptedProvider{}, nil
	case providerAnthropic:
		if rc.key == "" {
			return nil, fmt.Errorf("the agent configs need %s for --provider anthropic (use --provider scripted for a free run)",
				keyEnv)
		}
		if _, ok := usd(rc.Model, tokens{}, tokens{}); !ok {
			return nil, fmt.Errorf("no price for model %q; add it to the price table in cmd/tidewatch-bench/price.go", rc.Model)
		}
		return anthropic.New(rc.key, rc.Model), nil
	case providerOpenAI:
		if rc.PriceIn < 0 || rc.PriceOut < 0 {
			return nil, errors.New("--price-in and --price-out must not be negative")
		}
		if rc.BaseURL == "" {
			// An empty base URL would silently mean the paid api.openai.com.
			return nil, errors.New("--provider openai needs --base-url (for example http://localhost:11434/v1 " +
				"for a local server, or https://api.openai.com/v1 with --price-in, --price-out and --max-usd)")
		}
		if u, err := url.Parse(rc.BaseURL); err != nil || u.Host == "" {
			return nil, fmt.Errorf("--base-url %q is not a valid URL", rc.BaseURL)
		} else if !isLocalHost(u.Hostname()) && rc.PriceIn <= 0 && rc.PriceOut <= 0 {
			return nil, fmt.Errorf("%s is not a local server and may be a paid API: pass --price-in and --price-out "+
				"(USD per million tokens) so the spend cap can count cost, and --max-usd", u.Hostname())
		}
		if host, bad := llm.SendsKeyInCleartext(rc.BaseURL, rc.key != ""); bad {
			fmt.Fprintf(os.Stderr, "WARNING: --base-url uses plain http to %s and %s is set; the key is sent unencrypted. "+
				"Use https, or a loopback address for a local server\n", host, openaiKeyEnv)
		}
		return openai.New(rc.key, rc.Model, openai.WithBaseURL(rc.BaseURL)), nil
	}
	return nil, fmt.Errorf("--provider %q: want anthropic, openai or scripted", rc.Provider)
}

// isLocalHost reports hosts that cannot be a paid hosted API: loopback names and
// addresses, private and link-local IPs, and single-label or cluster-internal names
// (for example ollama.ollama.svc). Case and a trailing dot are normalised.
func isLocalHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || !strings.Contains(h, ".") ||
		strings.HasSuffix(h, ".svc") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".cluster.local") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

// paidProvider builds the provider and, for the paid one, insists on a spend cap.
func (rc *runConfig) paidProvider() (llm.Provider, error) {
	prov, err := rc.provider()
	if err != nil {
		return nil, err
	}
	// A local openai-compatible server at price 0 costs nothing and needs no cap.
	paid := rc.Provider == providerAnthropic || (rc.Provider == providerOpenAI && (rc.PriceIn > 0 || rc.PriceOut > 0))
	if paid && rc.MaxUSD <= 0 {
		return nil, errors.New("run: this plan makes paid model calls; refusing to start without a spend cap. " +
			"Pass --max-usd (for example --max-usd 5)")
	}
	return prov, nil
}

// harnessExec returns the executor that drives the real harness.
func (rc *runConfig) harnessExec(prov llm.Provider) executor {
	return func(ctx context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error) {
		td := filepath.Join(rc.Out, "transcripts") // file names carry the guardrails profile
		e, err := baselines.New(p.Config, sc, baselines.Options{
			Provider: prov, Model: rc.Model, Guardrails: harness.Guardrails(p.Guardrails),
		})
		if err != nil {
			return harness.Result{}, err
		}
		return e.Run(ctx, sc, p.Repeat, harness.Options{TranscriptDir: td, Seed: seed, Timeline: rc.Timeline})
	}
}

// modelFor is the model column of a config: only the agent calls a model.
func (rc *runConfig) modelFor(config string) string {
	if !baselines.IsAgent(config) {
		return ""
	}
	if rc.Provider == providerScripted {
		return scriptedModel
	}
	return rc.Model
}

func execute(ctx context.Context, rc runConfig, stdout io.Writer) error {
	m, err := loadMatrix(rc.Matrix)
	if err != nil {
		return err
	}
	runs, err := plan(m, planOptions{
		Only: rc.Only, Configs: rc.Configs, Repeats: rc.Repeats, Guardrails: rc.Guardrails, MatrixFile: rc.Matrix,
	})
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return errors.New("run: the filters select no runs")
	}
	for i := range runs {
		runs[i].Model = rc.modelFor(runs[i].Config)
	}
	var prov llm.Provider
	if slices.ContainsFunc(runs, func(p plannedRun) bool { return baselines.IsAgent(p.Config) }) {
		if prov, err = rc.paidProvider(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(rc.Out, 0o750); err != nil {
		return err
	}
	csvPath := filepath.Join(rc.Out, "results.csv")
	failPath := filepath.Join(rc.Out, "failed.csv")
	prior, err := readPrior(csvPath, failPath)
	if err != nil {
		return err
	}
	if !rc.Resume && len(prior.done) > 0 {
		return fmt.Errorf("%s already has results; pass --resume to continue it or choose another --out", csvPath)
	}
	out, err := openCSV(csvPath, csvHeader)
	if err != nil {
		return err
	}
	defer func() { _ = out.close() }()
	failOut, err := openCSV(failPath, failHeader)
	if err != nil {
		return err
	}
	defer func() { _ = failOut.close() }()

	load := rc.load
	if load == nil {
		load = scenario.Load
	}
	exec := rc.exec
	if exec == nil {
		exec = rc.harnessExec(prov)
	}
	exec = rc.withTimelines(exec)

	var (
		cur                *scenario.Scenario
		curID              string
		completed, already int
		failed             []string
		spent              = prior.spent
		agentRuns          = prior.agentRuns // runs that called the model, failed ones included
		total              = len(runs)
		meanAgent          = func() float64 { return divOrZero(spent, agentRuns) }
		sessionSpent       float64
	)
	for i, p := range runs {
		if prior.done[p.key()] {
			already++
			continue
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("interrupted before run %d of %d (%d completed this session, %d already done): %w",
				i+1, total, completed, already, err)
		}
		// Stop before a run that would take the estimate to the cap: the next agent run is
		// expected to cost the running mean (0 before any agent run, so the check is spent >= cap).
		next := 0.0
		if baselines.IsAgent(p.Config) {
			next = meanAgent()
		}
		if rc.MaxUSD > 0 && spent+next >= rc.MaxUSD {
			_, _ = fmt.Fprintf(stdout, "stopped: estimated spend $%.4f plus the next run's estimate $%.4f reaches "+
				"--max-usd %.2f; stopped before run %d of %d (%d completed this session). Continue with --resume.\n",
				spent, next, rc.MaxUSD, i+1, total, completed)
			return nil
		}
		if curID != p.ScenarioID {
			if cur, err = load(p.Path); err != nil {
				return fmt.Errorf("loading %s: %w", p.ScenarioID, err)
			}
			curID = p.ScenarioID
		}
		// The scenario's seed for every config and repeat: runs are paired (see the header comment).
		seed := cur.Seed
		t0 := time.Now()
		res, err := exec(ctx, cur, p, seed)
		wall := time.Since(t0).Seconds()
		cost := rc.resultCost(p.Model, res) // tokens of a failed run still count
		spent += cost
		sessionSpent += cost
		if baselines.IsAgent(p.Config) {
			agentRuns++
		}
		if err != nil {
			if ctx.Err() != nil {
				// Record the tokens already spent on the interrupted run so --max-usd counts them on resume.
				if werr := failOut.write([][]string{{p.ScenarioID, p.Config, p.Guardrails, strconv.Itoa(p.Repeat), p.Model,
					strconv.FormatFloat(cost, 'f', 6, 64), "interrupted: " + err.Error()}}); werr != nil {
					return werr
				}
				return fmt.Errorf("interrupted during run %d of %d (%s %s): %w", i+1, total, p.ScenarioID, p.Config, ctx.Err())
			}
			_, _ = fmt.Fprintf(stdout, "[%d/%d] %s %s %s r%d failed: %v (usd=$%.4f)\n",
				i+1, total, p.ScenarioID, p.Config, p.Guardrails, p.Repeat, err, cost)
			failed = append(failed, p.key())
			if werr := failOut.write([][]string{{p.ScenarioID, p.Config, p.Guardrails, strconv.Itoa(p.Repeat), p.Model,
				strconv.FormatFloat(cost, 'f', 6, 64), err.Error()}}); werr != nil {
				return werr
			}
			continue
		}
		completed++
		if err := out.write(rowsFor(cur, p, seed, res, cost, wall)); err != nil {
			return err
		}
		sum := summarize(res)
		_, _ = fmt.Fprintf(stdout, "[%d/%d] %s %s %s r%d breach_min=%.0f overprov_rm=%.0f "+
			"violations=%d skipped=%d inv=%d usd=$%.4f %.1fs\n",
			i+1, total, p.ScenarioID, p.Config, p.Guardrails, p.Repeat,
			sum.breach, sum.overprov, sum.violations, res.SkippedSteps, res.Investigations, cost, wall)
	}
	_, _ = fmt.Fprintf(stdout, "done: %d runs completed, %d failed this session; estimated spend $%.4f this session, "+
		"$%.4f in total; results in %s\n", completed, len(failed), sessionSpent, spent, csvPath)
	if len(failed) > 0 {
		return fmt.Errorf("%d runs failed (see %s; rerun with --resume): %s",
			len(failed), failPath, strings.Join(failed, ", "))
	}
	return nil
}

// resultCost estimates the spend of a run. The openai provider is priced by
// --price-in/--price-out; the anthropic one by the built-in price table.
func (rc *runConfig) resultCost(model string, res harness.Result) float64 {
	if rc.Provider == providerOpenAI {
		if model == "" { // configs that call no model
			return 0
		}
		return (float64(res.InputTokens)*rc.PriceIn + float64(res.OutputTokens)*rc.PriceOut +
			float64(res.CacheReadTokens)*rc.PriceIn*cacheReadFactor +
			float64(res.CacheWriteTokens)*rc.PriceIn*cacheWriteFactor) / 1e6
	}
	c, _ := usd(model,
		tokens{res.InputTokens, res.OutputTokens, res.CacheReadTokens, res.CacheWriteTokens},
		tokens{res.LongInputTokens, res.LongOutputTokens, res.LongCacheReadTokens, res.LongCacheWriteTokens})
	return c
}

func divOrZero(a float64, n int) float64 {
	if n == 0 {
		return 0
	}
	return a / float64(n)
}

type runSummary struct {
	breach, overprov float64
	violations       int
}

func summarize(res harness.Result) runSummary {
	var s runSummary
	for _, m := range res.PerWorkload {
		s.breach += m.BreachMinutes
		s.overprov += m.OverprovRM
		s.violations += m.SafetyViolation
	}
	return s
}

// rowsFor builds the CSV rows of a run, one per workload in scenario order; the first is the
// lead row, which carries the run-level columns.
func rowsFor(sc *scenario.Scenario, p plannedRun, seed int64, res harness.Result, cost, wall float64) [][]string {
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	rows := make([][]string, 0, len(sc.Workloads))
	for i, w := range sc.Workloads {
		m := res.PerWorkload[w.Name]
		row := []string{
			p.ScenarioID, p.Config, p.Guardrails, strconv.Itoa(p.Repeat), strconv.FormatInt(seed, 10), p.Model, w.Name,
			f(m.BreachMinutes), f(m.OverprovRM), f(m.UnderprovRM), strconv.Itoa(m.ScaleEvents), f(m.LiftRM),
			strconv.Itoa(m.SafetyViolation), "0",
			"0", "0", "0", "0", "0", "0", "false",
			"", "",
			"0", "0",
		}
		if lt, ok := res.Lead[w.Name]; ok {
			if lt.HasPrescale {
				row[21] = f(lt.Prescale.Seconds())
			}
			if lt.HasOverride {
				row[22] = f(lt.Override.Seconds())
			}
		}
		if i == 0 {
			row[13] = strconv.Itoa(res.SkippedSteps)
			row[14], row[15] = strconv.Itoa(res.Investigations), strconv.Itoa(res.LLMCalls)
			row[16], row[17] = strconv.Itoa(res.InputTokens), strconv.Itoa(res.OutputTokens)
			row[18], row[19] = strconv.FormatFloat(cost, 'f', 6, 64), strconv.FormatFloat(wall, 'f', 2, 64)
			row[20] = trueStr
			row[23], row[24] = strconv.Itoa(res.CacheReadTokens), strconv.Itoa(res.CacheWriteTokens)
		}
		rows = append(rows, row)
	}
	return rows
}

// failHeader is the failed.csv schema: runs that errored, with the spend of their tokens.
var failHeader = []string{"scenario", "config", "guardrails", "repeat", "model", "usd", "error"}

// csvOut appends flushed rows to a CSV file.
type csvOut struct {
	f *os.File
	w *csv.Writer
}

func openCSV(path string, header []string) (*csvOut, error) {
	st, err := os.Stat(path)
	fresh := errors.Is(err, os.ErrNotExist) || (err == nil && st.Size() == 0)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // output path
	if err != nil {
		return nil, err
	}
	o := &csvOut{f: f, w: csv.NewWriter(f)}
	if fresh {
		if err := o.write([][]string{header}); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return o, nil
}

func (o *csvOut) write(rows [][]string) error {
	if err := o.w.WriteAll(rows); err != nil { // WriteAll flushes
		return err
	}
	return o.f.Sync()
}

func (o *csvOut) close() error { return o.f.Close() }

// prior is what earlier sessions left in the output directory.
type prior struct {
	done      map[string]bool // keys of completed runs
	spent     float64         // usd of completed and failed runs
	agentRuns int             // runs that called the model, failed ones included
}

// readPrior reads results.csv and failed.csv; missing files are empty. Failed runs are not
// done (they run again on resume) but their spend counts.
func readPrior(resultsPath, failedPath string) (prior, error) {
	p := prior{done: map[string]bool{}}
	if err := migrateResults(resultsPath); err != nil {
		return p, err
	}
	rows, err := readRows(resultsPath, csvHeader)
	if err != nil {
		return p, err
	}
	for _, r := range rows {
		p.done[strings.Join([]string{r[0], r[1], r[2], r[3], r[5]}, "|")] = true
		if u, err := strconv.ParseFloat(r[18], 64); err == nil {
			p.spent += u
		}
		if baselines.IsAgent(r[1]) && r[20] == "true" {
			p.agentRuns++
		}
	}
	frows, err := readRows(failedPath, failHeader)
	if err != nil {
		return p, err
	}
	for _, r := range frows {
		if u, err := strconv.ParseFloat(r[5], 64); err == nil {
			p.spent += u
		}
		if baselines.IsAgent(r[1]) {
			p.agentRuns++
		}
	}
	return p, nil
}

// migrateResults upgrades a results.csv written before the cache token columns existed, so
// --resume can continue it. The new cells are empty: those runs did not record cache tokens,
// and an empty cell says so (report.py reads it as 0).
func migrateResults(path string) error {
	old := csvHeader[:len(csvHeader)-2]
	if !hasHeader(path, old) {
		return nil // missing file or current schema; readPrior reports real mismatches
	}
	rows, err := readRows(path, old)
	if err != nil {
		return err
	}
	out := [][]string{csvHeader}
	for _, r := range rows {
		out = append(out, append(slices.Clone(r), "", ""))
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // output path
	if err != nil {
		return err
	}
	if err := csv.NewWriter(f).WriteAll(out); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// hasHeader reports whether the first row of the CSV at path is header.
func hasHeader(path string, header []string) bool {
	f, err := os.Open(path) //nolint:gosec // output path
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	first, err := csv.NewReader(f).Read()
	return err == nil && slices.Equal(first, header)
}

func readRows(path string, header []string) ([][]string, error) {
	f, err := os.Open(path) //nolint:gosec // output path
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if !slices.Equal(rows[0], header) {
		return nil, fmt.Errorf("%s: header does not match this tidewatch-bench version", path)
	}
	return rows[1:], nil
}
