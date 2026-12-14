// Package harness runs the real Tidewatch operator code (policy controller, engine, agent
// runner, investigator, tools and override store) against the simulated world: SimCluster,
// SimProm and a fake clock. Only the world is simulated; an in-process envtest API server
// holds the Deployment, TidePolicy and TideWorkload objects.
//
// Runs share that API server and the process-global engine/agent metrics, so they run
// serially: Run holds a package-level mutex and concurrent calls queue.
//
// Safety accounting. Each step in which the engine evaluated a workload, the harness
// compares the TideWorkload's status DesiredReplicas (after overrides, before
// enforcement) with BaselineReplicas (the forecast's desire without overrides) via
// SimCluster.AccountLift: a violation is Desired < Baseline, and LiftRM accumulates the
// replica-minutes the agent added. This lift check is a near-tautological regression
// guard on engine.applyOverride, which can only raise the baseline. It is not the
// headline claim. "The agent never leaves less capacity than the baseline" is shown by the
// paired comparison of an agent run with the baseline run of the same scenario and seed
// (common random numbers): agent underprov_rm and breach_min must be <= the baseline's,
// and override waste is agent overprov_rm minus baseline overprov_rm. That comparison is
// empirical, not a proof, because enforcer state (cooldowns, rate limits) diverges between
// the runs after the first override.
package harness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
	"github.com/aayushsss1/tidewatch/internal/agent"
	"github.com/aayushsss1/tidewatch/internal/controller"
	"github.com/aayushsss1/tidewatch/internal/engine"
	"github.com/aayushsss1/tidewatch/internal/overrides"
	"github.com/aayushsss1/tidewatch/internal/signal"
	"github.com/aayushsss1/tidewatch/pkg/llm"
	"github.com/aayushsss1/tidewatch/pkg/llm/transcript"
	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/promsim"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

// ControllerNamespace is the SimCluster namespace in Controller mode, where no Kubernetes
// objects exist. Controllers address workloads as {ControllerNamespace, workload name}.
const ControllerNamespace = "sim"

const (
	loadQuery    = `sum(rate(http_requests_total{app="{{.Name}}"}[1m]))`
	promURL      = "http://promsim.invalid"
	labelEnabled = "tidewatch.dev/enabled"
	labelApp     = "app"
	policyName   = "policy"
	reconcileMax = 20
)

// Guardrails is a guardrail profile for the Tidewatch policy.
type Guardrails string

const (
	// GuardrailsMatched is the benchmark default: step limits as loose as the HPA's
	// (max step = the policy's maxReplicas) and short cooldowns, with the HPA's 300s
	// scale-down stabilization, so the comparison is not decided by the CRD's conservative
	// defaults.
	GuardrailsMatched Guardrails = "matched"
	// GuardrailsDefault keeps the CRD defaults (scale up +5 per 60s, scale down -2 per 300s,
	// 10m stabilization): "Tidewatch with safety rails".
	GuardrailsDefault Guardrails = "default"
	// GuardrailsNone removes the guardrails: no cooldowns, no scale-down stabilization and
	// a max step of the policy's maxReplicas. Simulator only (the CRD has no way to switch
	// the guardrails off); it measures what the guardrails buy.
	GuardrailsNone Guardrails = "none"
)

// matchedCooldown is the cooldown of the matched profile. It must not be 0: the CRD's
// omitzero would re-default a zero duration to 60s.
const (
	matchedCooldown      = 15 * time.Second
	matchedStabilization = 300 * time.Second
	// noneWindow is the cooldown and stabilization of the none profile: the smallest
	// non-zero duration (0 would be re-defaulted), far below the 1-minute step.
	noneWindow = time.Nanosecond
)

// resolve maps the zero value to the benchmark default.
func (g Guardrails) resolve() (Guardrails, error) {
	switch g {
	case "", GuardrailsMatched:
		return GuardrailsMatched, nil
	case GuardrailsDefault, GuardrailsNone:
		return g, nil
	}
	return "", fmt.Errorf("harness: unknown guardrails profile %q (want %s, %s or %s)",
		g, GuardrailsMatched, GuardrailsDefault, GuardrailsNone)
}

// Config selects what drives the cluster in one run.
type Config struct {
	Name     string // "tidewatch-baseline" | "tidewatch-agent" | a baseline's name
	Agent    bool
	Provider llm.Provider // nil when !Agent
	Model    string
	// Ablations removes inputs from the agent (ablation study); the zero value is the full agent.
	Ablations agent.Ablations
	// Guardrails is the Tidewatch guardrail profile; empty means GuardrailsMatched. It is
	// ignored in Controller mode.
	Guardrails Guardrails
	// RuleOverrides, when set, is the regex-rule hook: a deterministic stand-in for the
	// agent. After a note is published and before engine.Step, the harness calls it with
	// the newly published note (once per note) and the engine snapshots from the previous
	// step, keyed by workload name. Each returned override is added to the override store
	// (ApprovedBy "rule", IncidentID "rule-<n>"), so the engine's guardrails apply.
	RuleOverrides func(now time.Time, notes []scenario.Note, snaps map[string]engine.Snapshot) []RuleOverride
}

// RuleOverride is a deterministic override returned by Config.RuleOverrides for one
// workload (by scenario workload name). End is clamped to overrides.MaxWindow by the store.
type RuleOverride struct {
	Workload    string
	MinReplicas int32
	Start, End  time.Time
	Reason      string
}

// Controller is a non-Tidewatch baseline that acts on SimCluster directly. Workloads are
// addressed as {ControllerNamespace, name}.
type Controller interface {
	Name() string
	Step(ctx context.Context, now time.Time, sc *scenario.Scenario, cl *cluster.SimCluster) error
}

// Options tunes a run.
type Options struct {
	Epoch         time.Time  // absolute time of trace offset 0; default scenario.DefaultEpoch
	TranscriptDir string     // agent transcripts are written here when set
	EnvtestAssets string     // envtest binaries; default $KUBEBUILDER_ASSETS or <repo>/bin/k8s/*
	Controller    Controller // when set, Tidewatch is NOT run and the controller drives the cluster
	Seed          int64      // startup-delay seed; default the scenario's
	// Timeline makes a Tidewatch run record, per step, the engine's baseline desired replicas
	// and the active override floor in Result.Timeline. It changes no metric.
	Timeline bool
}

// StepExtra is what a Tidewatch run knows about one accounted step beyond the cluster's
// Sample: the engine's desired replicas without overrides, and the highest active override
// floor (0 when none). It is keyed in Result.Timeline by the Sample's T, the end of the step.
type StepExtra struct {
	BaselineDesired int32
	OverrideFloor   int32
}

// Result is the outcome of one run.
type Result struct {
	Scenario, Config string
	Repeat           int
	Model            string
	// Guardrails is the profile a Tidewatch run used; empty for Controller baselines.
	Guardrails  Guardrails
	PerWorkload map[string]cluster.Metrics
	// Investigations counts only investigations that reached the provider (not skipped for
	// budget, breaker, or a missed deadline).
	Investigations int
	LLMCalls       int
	InputTokens    int
	OutputTokens   int
	// CacheReadTokens and CacheWriteTokens are prompt tokens served from or written to the
	// provider's prompt cache. They are not part of InputTokens.
	CacheReadTokens  int
	CacheWriteTokens int
	// LongInputTokens, LongOutputTokens, LongCacheReadTokens and LongCacheWriteTokens are the
	// part of the totals above that belong to calls whose whole prompt (input plus cache
	// reads and writes) exceeded LongPromptTokens, which some models price higher.
	LongInputTokens      int
	LongOutputTokens     int
	LongCacheReadTokens  int
	LongCacheWriteTokens int
	TranscriptPath       string
	// SkippedSteps counts workload-steps the engine did not evaluate (see checkEvaluated),
	// with SkippedReasons breaking them down. Tidewatch configs only; expected to be 0.
	SkippedSteps   int
	SkippedReasons map[string]int
	// Lead holds each workload's lead-time metrics for the scenario's first event (see
	// ComputeLead); a workload the event does not reach has no entry.
	Lead map[string]LeadTimes
	// Timeline holds, for each workload, the StepExtra of every step the engine evaluated,
	// keyed by the step's end (cluster.Sample.T). Only set with Options.Timeline, and only for
	// Tidewatch configs (controller baselines have no baseline desired).
	Timeline map[string]map[time.Time]StepExtra
}

var (
	runMu      sync.Mutex
	runCounter atomic.Int64
)

// LongPromptTokens is the prompt size above which a call is tallied as a long call in
// Result.LongInputTokens and the other Long* totals. The prompt size counts cached tokens.
const LongPromptTokens = 100_000

// countingProvider counts model calls and tokens for one run.
type countingProvider struct {
	llm.Provider
	calls, in, out, cacheRead, cacheWrite atomic.Int64
	longIn, longOut, longRead, longWrite  atomic.Int64
}

func (c *countingProvider) Turn(ctx context.Context, req llm.TurnRequest) (llm.TurnResponse, error) {
	c.calls.Add(1)
	resp, err := c.Provider.Turn(ctx, req)
	c.in.Add(int64(resp.InputTokens))
	c.out.Add(int64(resp.OutputTokens))
	c.cacheRead.Add(int64(resp.CacheReadTokens))
	c.cacheWrite.Add(int64(resp.CacheWriteTokens))
	if resp.InputTokens+resp.CacheReadTokens+resp.CacheWriteTokens > LongPromptTokens {
		c.longIn.Add(int64(resp.InputTokens))
		c.longOut.Add(int64(resp.OutputTokens))
		c.longRead.Add(int64(resp.CacheReadTokens))
		c.longWrite.Add(int64(resp.CacheWriteTokens))
	}
	return resp, err
}

// lateSink forwards triggers to the runner, which is built after the engine it needs.
type lateSink struct{ r atomic.Pointer[agent.Runner] }

func (s *lateSink) Submit(t signal.Trigger) {
	if r := s.r.Load(); r != nil {
		r.Submit(t)
	}
}

// loadFn returns the offered load of workload w over the slot ending at t.
type loadFn func(w string, t time.Time) float64

func newLoadFn(sc *scenario.Scenario) loadFn {
	series := map[string][]float64{}
	var first time.Time
	for _, w := range sc.Workloads {
		s := sc.Series(w.Name)
		vals := make([]float64, len(s.Points))
		for i, p := range s.Points {
			vals[i] = p.V
		}
		series[w.Name] = vals
		if len(s.Points) > 0 {
			first = s.Points[0].T
		}
	}
	return func(w string, t time.Time) float64 {
		vals := series[w]
		i := int(t.Sub(first) / sc.Step)
		if i < 0 || i >= len(vals) {
			return 0
		}
		return vals[i]
	}
}

// Run simulates sc under cfg and returns its metrics. Every run starts warm: each workload's
// initial replicas are Needed(max load over [t0, t0 + startupDelayMean + step]), clamped to
// its bounds, the same for all configurations (see the sizing loop below).
func Run(ctx context.Context, sc *scenario.Scenario, cfg Config, repeat int, opts Options) (Result, error) {
	runMu.Lock()
	defer runMu.Unlock()
	epoch := opts.Epoch
	if epoch.IsZero() {
		epoch = scenario.DefaultEpoch
	}
	seed := opts.Seed
	if seed == 0 {
		seed = sc.Seed
	}
	cp := *sc // shallow copy: Series only reads shared state
	cp.Epoch = epoch
	sc = &cp

	name := cfg.Name
	if opts.Controller != nil && name == "" {
		name = opts.Controller.Name()
	}
	res := Result{Scenario: sc.Name, Config: name, Repeat: repeat, Model: cfg.Model}
	if opts.Controller == nil {
		g, err := cfg.Guardrails.resolve()
		if err != nil {
			return res, err
		}
		cfg.Guardrails, res.Guardrails = g, g
	}
	if cfg.Agent && cfg.Provider == nil {
		return res, errors.New("harness: Agent config needs a Provider")
	}
	if cfg.Agent && opts.Controller != nil {
		return res, errors.New("harness: Agent and Controller are mutually exclusive")
	}
	if cfg.Agent && res.Model == "" {
		res.Model = cfg.Provider.Model()
	}

	clk := clocktesting.NewFakeClock(sc.StartTime())
	cl := cluster.New(seed, clk)
	load := newLoadFn(sc)

	r := &run{
		sc: sc, cfg: cfg, clk: clk, cl: cl, load: load, res: &res, ns: ControllerNamespace,
	}
	if opts.Controller == nil {
		r.ns = fmt.Sprintf("run-%d", runCounter.Add(1))
	}
	for _, w := range sc.Workloads {
		// Warm start, identical for every config: the system ran before the window opened,
		// so it starts sized for the peak of the first startupDelay + one step, the window
		// the oracle looks ahead over. This removes cold-start artifacts (a trace burst in
		// the first minutes that no config could provision for).
		l0 := 0.0
		for t := sc.StartTime(); !t.After(sc.StartTime().Add(w.StartupDelay + sc.Step)); t = t.Add(sc.Step) {
			l0 = max(l0, load(w.Name, t))
		}
		needed := cluster.Needed(l0, w.Capacity, cluster.DefaultHeadroom)
		initial := min(max(needed, int32(w.MinReplicas)), int32(w.MaxReplicas)) //nolint:gosec // small
		cl.AddWorkload(r.ns, w.Name, cluster.WorkloadSpec{
			CapacityRPS: w.Capacity, StartupDelay: cluster.Delay{Mean: w.StartupDelay}, Initial: initial,
		})
	}

	if opts.Timeline && opts.Controller == nil {
		r.timeline = map[string]map[time.Time]StepExtra{}
		res.Timeline = r.timeline
	}
	var err error
	if opts.Controller != nil {
		err = r.loopController(ctx, opts.Controller)
	} else {
		err = r.runTidewatch(ctx, opts, repeat)
	}
	if err != nil {
		return res, err
	}
	res.PerWorkload = map[string]cluster.Metrics{}
	for i, w := range sc.Workloads {
		m, err := cl.Metrics(r.ns, w.Name)
		if err != nil {
			return res, err
		}
		res.PerWorkload[w.Name] = m
		if start, end, ok := eventWindow(sc, w, i == 0); ok {
			if res.Lead == nil {
				res.Lead = map[string]LeadTimes{}
			}
			res.Lead[w.Name] = ComputeLead(m.Samples, w.Capacity, start, end, slices.Collect(maps.Values(r.spans[w.Name])))
		}
	}
	return res, nil
}

// run is the state of one simulation.
type run struct {
	sc   *scenario.Scenario
	cfg  Config
	clk  *clocktesting.FakeClock
	cl   *cluster.SimCluster
	load loadFn
	res  *Result
	ns   string
	// spans are the override windows seen in the store, by workload name then override ID:
	// the first start seen and the latest end seen.
	spans map[string]map[string]Span
	// timeline is Result.Timeline under construction; nil unless Options.Timeline.
	timeline map[string]map[time.Time]StepExtra
}

// recordSpans notes every override in the store, to measure override lead times.
func (r *run) recordSpans(store *overrides.Store, uids map[string]types.UID) {
	for w, uid := range uids {
		ovs, _, _ := store.Snapshot(uid)
		for _, o := range ovs {
			if r.spans == nil {
				r.spans = map[string]map[string]Span{}
			}
			if r.spans[w] == nil {
				r.spans[w] = map[string]Span{}
			}
			sp, seen := r.spans[w][o.ID]
			if !seen {
				sp.Start = o.Start.Time
			}
			sp.End = o.End.Time
			r.spans[w][o.ID] = sp
		}
	}
}

// recordTimeline stores the step that began at t: each evaluated workload's baseline
// desired replicas and the highest override floor active at t.
func (r *run) recordTimeline(
	store *overrides.Store, uids map[string]types.UID, evaluated map[string]v1.TideWorkload, t time.Time,
) {
	if r.timeline == nil {
		return
	}
	end := t.Add(r.sc.Step)
	for w, tw := range evaluated {
		ex := StepExtra{BaselineDesired: tw.Status.BaselineReplicas}
		ovs, _, _ := store.Snapshot(uids[w])
		for _, o := range ovs {
			if !t.Before(o.Start.Time) && t.Before(o.End.Time) {
				ex.OverrideFloor = max(ex.OverrideFloor, o.MinReplicas)
			}
		}
		if r.timeline[w] == nil {
			r.timeline[w] = map[time.Time]StepExtra{}
		}
		r.timeline[w][end] = ex
	}
}

// advance moves the clock one step and accounts the slot that just elapsed.
func (r *run) advance(t time.Time) {
	r.clk.SetTime(t.Add(r.sc.Step))
	next := r.clk.Now()
	loads := make(map[cluster.Key]float64, len(r.sc.Workloads))
	for _, w := range r.sc.Workloads {
		loads[cluster.Key{Namespace: r.ns, Name: w.Name}] = r.load(w.Name, next)
	}
	r.cl.Account(next, r.sc.Step, loads)
}

func (r *run) loopController(ctx context.Context, c Controller) error {
	for t := r.sc.StartTime(); t.Before(r.sc.EndTime()); t = t.Add(r.sc.Step) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.Step(ctx, t, r.sc, r.cl); err != nil {
			return fmt.Errorf("controller %s at %s: %w", c.Name(), t.Format(time.RFC3339), err)
		}
		r.advance(t)
	}
	return nil
}

func dur(d time.Duration) metav1.Duration { return metav1.Duration{Duration: d} }

func (r *run) objects(ctx context.Context, c client.Client) error {
	sc := r.sc
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.ns}}); err != nil {
		return err
	}
	minR, maxR := int32(sc.Workloads[0].MinReplicas), int32(sc.Workloads[0].MaxReplicas) //nolint:gosec // small
	for _, w := range sc.Workloads {
		minR, maxR = min(minR, int32(w.MinReplicas)), max(maxR, int32(w.MaxReplicas)) //nolint:gosec // small
	}
	for _, w := range sc.Workloads {
		labels := map[string]string{labelApp: w.Name, labelEnabled: "true"}
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: w.Name, Namespace: r.ns, Labels: labels,
				Annotations: map[string]string{
					v1.AnnoTargetPerRep: strconv.FormatFloat(w.Capacity, 'f', -1, 64),
					v1.AnnoMinReplicas:  strconv.Itoa(w.MinReplicas),
					v1.AnnoMaxReplicas:  strconv.Itoa(w.MaxReplicas),
				},
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(w.MinReplicas)), //nolint:gosec // small
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{labelApp: w.Name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelApp: w.Name}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "registry.invalid/app:1"}}},
				},
			},
		}
		if err := c.Create(ctx, d); err != nil {
			return err
		}
	}
	pol := &v1.TidePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: r.ns},
		Spec: v1.TidePolicySpec{
			Mode:       v1.ModeActive,
			Prometheus: v1.PrometheusSpec{URL: promURL},
			Selector: v1.WorkloadSelector{
				LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelEnabled: "true"}},
				Kinds:         []v1.TargetKind{{APIVersion: "apps/v1", Kind: "Deployment"}},
			},
			Load: v1.LoadSpec{
				DefaultProfile: "rps",
				Profiles: map[string]v1.LoadProfile{"rps": {
					Query:            loadQuery,
					TargetPerReplica: strconv.FormatFloat(sc.Workloads[0].Capacity, 'f', -1, 64),
				}},
			},
			Forecasting: v1.ForecastingSpec{History: dur(sc.History), Step: dur(sc.Step)},
			Guardrails:  v1.GuardrailsSpec{MinReplicas: &minR, MaxReplicas: maxR},
		},
	}
	switch r.cfg.Guardrails {
	case GuardrailsMatched:
		pol.Spec.Guardrails.ScaleUp = v1.ScaleUpPolicy{MaxStep: maxR, Cooldown: dur(matchedCooldown)}
		pol.Spec.Guardrails.ScaleDown = v1.ScaleDownPolicy{
			MaxStep: maxR, Cooldown: dur(matchedCooldown), StabilizationWindow: dur(matchedStabilization),
		}
	case GuardrailsNone:
		pol.Spec.Guardrails.ScaleUp = v1.ScaleUpPolicy{MaxStep: maxR, Cooldown: dur(noneWindow)}
		pol.Spec.Guardrails.ScaleDown = v1.ScaleDownPolicy{
			MaxStep: maxR, Cooldown: dur(noneWindow), StabilizationWindow: dur(noneWindow),
		}
	}
	if r.cfg.Agent {
		pol.Spec.Agent = v1.AgentSpec{Enabled: true, Approval: "Auto"}
	}
	return c.Create(ctx, pol)
}

// reconcile runs the policy controller until each workload has a TideWorkload whose
// Conflict condition is set, and returns the TideWorkloads by workload name.
func (r *run) reconcile(
	ctx context.Context, rec *controller.TidePolicyReconciler,
) (map[string]types.NamespacedName, error) {
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: r.ns, Name: policyName}}
	out := map[string]types.NamespacedName{}
	for range reconcileMax {
		if _, err := rec.Reconcile(ctx, req); err != nil {
			return nil, err
		}
		var list v1.TideWorkloadList
		if err := rec.List(ctx, &list, client.InNamespace(r.ns)); err != nil {
			return nil, err
		}
		for i := range list.Items {
			tw := &list.Items[i]
			if meta.FindStatusCondition(tw.Status.Conditions, v1.CondConflict) != nil {
				out[tw.Spec.TargetRef.Name] = client.ObjectKeyFromObject(tw)
			}
		}
		if len(out) == len(r.sc.Workloads) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("harness: policy controller did not create %d TideWorkloads", len(r.sc.Workloads))
}

// cleanup removes the run's policy and TideWorkloads so later runs' engines never see them.
func (r *run) cleanup(rec *controller.TidePolicyReconciler) {
	ctx := context.Background()
	pol := &v1.TidePolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: r.ns}}
	_ = rec.Delete(ctx, pol)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pol)}
	for range 3 {
		_, _ = rec.Reconcile(ctx, req)
	}
	var list v1.TideWorkloadList
	if rec.List(ctx, &list, client.InNamespace(r.ns)) == nil {
		for i := range list.Items {
			tw := &list.Items[i]
			if len(tw.Finalizers) > 0 {
				tw.Finalizers = nil
				_ = rec.Update(ctx, tw)
			}
			_ = rec.Delete(ctx, tw)
		}
	}
}

func (r *run) publishNote(ctx context.Context, c client.Client, text string) error {
	pol := &v1.TidePolicy{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: r.ns, Name: policyName}, pol); err != nil {
		return err
	}
	pol.Spec.Agent.Context.Notes = text
	return c.Update(ctx, pol)
}

func (r *run) runTidewatch(ctx context.Context, opts Options, repeat int) error {
	c, sch, err := newClient(opts.EnvtestAssets)
	if err != nil {
		return err
	}
	if err := r.objects(ctx, c); err != nil {
		return fmt.Errorf("harness: creating objects: %w", err)
	}
	rec := &controller.TidePolicyReconciler{Client: c, Scheme: sch}
	defer r.cleanup(rec)
	tws, err := r.reconcile(ctx, rec)
	if err != nil {
		return err
	}
	uids := map[string]types.UID{}
	for w, key := range tws {
		var tw v1.TideWorkload
		if err := c.Get(ctx, key, &tw); err != nil {
			return err
		}
		uids[w] = tw.UID
	}

	sim := promsim.New(r.sc, r.clk, r.sc.Epoch, nil)
	store := overrides.NewStore()
	eo := engine.Options{
		Clock: r.clk, PromFactory: sim.Factory(), Scale: r.cl, Overrides: store, APIReader: c,
		// The simulator runs on a fake clock: nothing may depend on wall-clock time, so every
		// policy's pass is awaited in full and no deadline applies.
		Phase1Deadline: -1, StepWait: -1,
	}
	sink := &lateSink{}
	if r.cfg.Agent {
		eo.Triggers = sink
	}
	eng := engine.New(c, eo)

	var runner *agent.Runner
	var counter *countingProvider
	var tw *transcript.Writer
	if r.cfg.Agent {
		counter = &countingProvider{Provider: r.cfg.Provider}
		var investigations atomic.Int64
		defer func() { r.res.Investigations = int(investigations.Load()) }()
		ro := agent.RunnerOptions{
			Workers: 1, Clock: r.clk, Provider: counter, PromFactory: sim.Factory(),
			Observer: func(incident string) func(llm.Turn) {
				investigations.Add(1)
				if tw == nil {
					return nil
				}
				return tw.Observer(incident)
			},
			Ablations: r.cfg.Ablations,
		}
		if opts.TranscriptDir != "" {
			if err := os.MkdirAll(opts.TranscriptDir, 0o750); err != nil {
				return err
			}
			path := filepath.Join(opts.TranscriptDir,
				fmt.Sprintf("%s-%s-%s-%d.jsonl", r.sc.Name, r.res.Config, r.res.Guardrails, repeat))
			f, err := os.Create(path) //nolint:gosec // harness output path
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			tw, r.res.TranscriptPath = transcript.NewWriter(f), path
		}
		runner = agent.NewRunner(c, c, eng, store, &record.FakeRecorder{}, ro)
		sink.r.Store(runner)
		defer func() {
			r.res.LLMCalls = int(counter.calls.Load())
			r.res.InputTokens, r.res.OutputTokens = int(counter.in.Load()), int(counter.out.Load())
			r.res.CacheReadTokens, r.res.CacheWriteTokens = int(counter.cacheRead.Load()), int(counter.cacheWrite.Load())
			r.res.LongInputTokens, r.res.LongOutputTokens = int(counter.longIn.Load()), int(counter.longOut.Load())
			r.res.LongCacheReadTokens, r.res.LongCacheWriteTokens = int(counter.longRead.Load()), int(counter.longWrite.Load())
		}()
	}

	notes := r.sc.Notes()
	ruleSeq := 0
	var pendingRules []scenario.Note
	for t := r.sc.StartTime(); t.Before(r.sc.EndTime()); t = t.Add(r.sc.Step) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 1. Publish every note due, oldest first and separated by a blank line, so the
		// newest is last; triggers see the text at the next engine.Step.
		due := 0
		for due < len(notes) && !notes[due].PublishAt.After(t) {
			due++
		}
		if due > 0 {
			texts := make([]string, due)
			for i, n := range notes[:due] {
				texts[i] = n.Text
			}
			pendingRules = append(pendingRules, notes[:due]...)
			notes = notes[due:]
			if err := r.publishNote(ctx, c, strings.Join(texts, "\n\n")); err != nil {
				return fmt.Errorf("harness: publishing note: %w", err)
			}
		}
		// The rule hook needs a snapshot of every workload; before the engine's first step
		// there is none, so the notes wait for the next step.
		if len(pendingRules) > 0 && r.cfg.RuleOverrides != nil {
			done, err := r.applyRules(t, pendingRules, eng, store, uids, &ruleSeq)
			if err != nil {
				return err
			}
			if done {
				pendingRules = nil
			}
		}
		// 2. The engine evaluates the slot ending at t.
		eng.Step(ctx)
		evaluated, err := r.checkEvaluated(ctx, c, eng, tws, uids, t)
		if err != nil {
			return err
		}
		// 3. Agent: incident loop, then investigations, with the clock frozen.
		if runner != nil {
			runner.RunOnce(ctx)
			runner.RunPending(ctx)
		}
		r.recordSpans(store, uids)
		r.recordTimeline(store, uids, evaluated, t)
		// 4+5. Advance one step and account the slot; then account the agent's lift.
		r.advance(t)
		r.accountLift(evaluated)
	}
	if tw != nil {
		return tw.Err()
	}
	return nil
}

// Reasons reported in Result.SkippedReasons besides the Forecasting condition's own.
const (
	skipNoConflict   = "no_conflict_condition"
	skipNotEvaluated = "not_evaluated"
)

// checkEvaluated verifies, after engine.Step at t, that the engine evaluated every
// workload this step, and returns the TideWorkloads that were. The signal is the engine
// Snapshot, which is saved only on a successful evaluation, and whose Now is the step it
// evaluated. (TideWorkload status Decisions[0].Time is not usable: the engine only adds a
// decision when it differs from the previous one, so its time is stale in steady state.)
// A workload that was not evaluated is counted in SkippedSteps with the reason taken from
// its Forecasting condition (metrics_unavailable, insufficient_data, no_data, ...), a
// missing Conflict condition, or "not_evaluated".
func (r *run) checkEvaluated(
	ctx context.Context, c client.Client, eng *engine.Engine,
	tws map[string]types.NamespacedName, uids map[string]types.UID, t time.Time,
) (map[string]v1.TideWorkload, error) {
	ok := map[string]v1.TideWorkload{}
	for _, w := range r.sc.Workloads {
		var tw v1.TideWorkload
		if err := c.Get(ctx, tws[w.Name], &tw); err != nil {
			return nil, err
		}
		reason := ""
		switch sn, have := eng.Snapshot(uids[w.Name]); {
		case meta.FindStatusCondition(tw.Status.Conditions, v1.CondConflict) == nil:
			reason = skipNoConflict
		case !have || !sn.Now.Equal(t.Truncate(r.sc.Step)):
			reason = skipNotEvaluated
			if f := meta.FindStatusCondition(tw.Status.Conditions, v1.CondForecasting); f != nil &&
				f.Status == metav1.ConditionFalse {
				reason = f.Reason
			}
		}
		if reason != "" {
			r.res.SkippedSteps++
			if r.res.SkippedReasons == nil {
				r.res.SkippedReasons = map[string]int{}
			}
			r.res.SkippedReasons[reason]++
			continue
		}
		ok[w.Name] = tw
	}
	return ok, nil
}

// accountLift records the agent's lift and safety violations for the step that began at t,
// for the workloads the engine evaluated this step.
func (r *run) accountLift(evaluated map[string]v1.TideWorkload) {
	for _, w := range r.sc.Workloads {
		if tw, ok := evaluated[w.Name]; ok {
			r.cl.AccountLift(r.sc.Step, cluster.Key{Namespace: r.ns, Name: w.Name},
				tw.Status.BaselineReplicas, tw.Status.DesiredReplicas)
		}
	}
}

// applyRules calls the regex-rule hook for newly published notes and adds its overrides to
// the store. Snapshots are the engine's evaluation of the previous step, so Actual is the
// load at publish time. It reports false, without calling the hook, when some workload
// has no snapshot yet.
func (r *run) applyRules(
	now time.Time, notes []scenario.Note, eng *engine.Engine, store *overrides.Store,
	uids map[string]types.UID, seq *int,
) (bool, error) {
	snaps := map[string]engine.Snapshot{}
	for w, uid := range uids {
		if sn, ok := eng.Snapshot(uid); ok {
			snaps[w] = sn
		}
	}
	if len(snaps) < len(uids) {
		return false, nil
	}
	for _, ro := range r.cfg.RuleOverrides(now, notes, snaps) {
		uid, ok := uids[ro.Workload]
		if !ok {
			return false, fmt.Errorf("harness: rule override for unknown workload %q", ro.Workload)
		}
		*seq++
		id := fmt.Sprintf("rule-%d", *seq)
		err := store.AddOverride(uid, v1.Override{
			ID: id, IncidentID: id, MinReplicas: ro.MinReplicas,
			Start: metav1.NewTime(ro.Start), End: metav1.NewTime(ro.End),
			Reason: ro.Reason, ApprovedBy: "rule",
		})
		if err != nil {
			return false, fmt.Errorf("harness: adding rule override: %w", err)
		}
	}
	return true, nil
}
