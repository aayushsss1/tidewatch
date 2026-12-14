// Package engine runs the predictive-autoscaling control loop.
package engine

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
	"github.com/aayushsss1/tidewatch/internal/overrides"
	"github.com/aayushsss1/tidewatch/internal/signal"
	"github.com/aayushsss1/tidewatch/internal/workload"
	"github.com/aayushsss1/tidewatch/pkg/forecast"
	"github.com/aayushsss1/tidewatch/pkg/prom"
)

const (
	reasonMetricsUnavailable = "metrics_unavailable"
	reasonInvalidConfig      = "invalid_config"
	reasonNoData             = "no_data"
	reasonScaleFailed        = "scale_failed"
	reasonNotSelected        = "not_selected"
	seasonalNaiveName        = "seasonal-naive"
	defaultPromTimeout       = 10 * time.Second
	// maxPromTimeout caps a policy's per-request Prometheus timeout whatever the
	// CRD said (older objects, other API clients). It matches the CRD's CEL rule.
	maxPromTimeout = 30 * time.Second
	// defaultPhase1Deadline bounds how long one Step waits for Prometheus data.
	defaultPhase1Deadline = 30 * time.Second
	reasonURLNotAllowed   = v1.ReasonPrometheusURLNotAllowed
	// msgPrometheusFailed is the only Prometheus failure text that reaches status:
	// client errors can carry upstream response bodies, so they go to the log.
	msgPrometheusFailed = "Prometheus query failed; see operator logs"
	msgURLNotAllowed    = "spec.prometheus.url is not allowed by the operator's --allowed-prometheus-urls"
)

// Options configures an Engine. Zero values select the documented defaults.
type Options struct {
	Workers            int           // default 8
	Tick               time.Duration // default 5s
	DryRun             bool
	DefaultTimeToReady time.Duration // default 60s
	Clock              clock.Clock
	PromFactory        func(url string, timeout time.Duration) (prom.Querier, error)
	Scale              workload.ScaleClient // default workload.NewScaleClient(c)
	Overrides          *overrides.Store     // nil disables overrides: the engine behaves as in M1
	APIReader          client.Reader        // uncached reader for ops-note ConfigMaps; nil skips them
	Triggers           TriggerSink          // nil disables trigger detection entirely
	// AllowCrossNamespace is --allow-cross-namespace-policies: when false a policy
	// may act only on workloads in its own namespace.
	AllowCrossNamespace bool
	// AllowedPrometheusURLs restricts policy Prometheus URLs; nil allows any.
	AllowedPrometheusURLs *prom.Allowlist
	// Phase1Deadline bounds how long a Step waits for Prometheus data before
	// skipping the workloads still waiting. Default 30s.
	Phase1Deadline time.Duration
}

type promEntry struct {
	q   prom.Querier
	col *Collector
}

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

// Engine is a manager.Runnable that evaluates every TideWorkload each tick.
type Engine struct {
	c     client.Client
	scale workload.ScaleClient
	opts  Options
	clock clock.Clock
	ov    *overrides.Store

	debounce   *signal.Debouncer
	notesMu    sync.Mutex
	notesCache map[v1.PolicyRef]*notesEntry

	mu     sync.Mutex
	states map[types.UID]*wlState
	proms  map[string]*promEntry
	snaps  map[types.UID]Snapshot
}

// New builds an Engine, applying defaults to opts.
func New(c client.Client, opts Options) *Engine {
	if opts.Workers <= 0 {
		opts.Workers = 8
	}
	if opts.Tick <= 0 {
		opts.Tick = 5 * time.Second
	}
	if opts.DefaultTimeToReady <= 0 {
		opts.DefaultTimeToReady = 60 * time.Second
	}
	if opts.Phase1Deadline <= 0 {
		opts.Phase1Deadline = defaultPhase1Deadline
	}
	if opts.Clock == nil {
		opts.Clock = clock.RealClock{}
	}
	if opts.PromFactory == nil {
		opts.PromFactory = prom.New
	}
	if opts.Scale == nil {
		opts.Scale = workload.NewScaleClient(c)
	}
	registerMetrics()
	return &Engine{
		c: c, scale: opts.Scale, opts: opts, clock: opts.Clock, ov: opts.Overrides,
		states: map[types.UID]*wlState{}, proms: map[string]*promEntry{}, snaps: map[types.UID]Snapshot{},
		debounce: signal.NewDebouncer(), notesCache: map[v1.PolicyRef]*notesEntry{},
	}
}

// NeedLeaderElection makes the manager run the engine on the leader only.
func (e *Engine) NeedLeaderElection() bool { return true }

// Start ticks until ctx is cancelled.
func (e *Engine) Start(ctx context.Context) error {
	for {
		e.Step(ctx)
		t := e.clock.NewTimer(e.opts.Tick)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C():
		}
	}
}

func (e *Engine) stateCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.states)
}

// Step runs one tick: phase 1 gathers and forecasts in parallel, phase 2
// enforces guardrails and writes status sequentially per policy.
func (e *Engine) Step(ctx context.Context) {
	log := logf.Log.WithName("engine")
	var list v1.TideWorkloadList
	if err := e.c.List(ctx, &list); err != nil {
		log.Error(err, "Listing TideWorkloads")
		return
	}
	e.prune(&list)
	e.syncOverrides(&list)

	// Phase 1 runs one worker pool per policy, all under one deadline, and a
	// policy's phase 2 starts as soon as its own phase 1 is done. A policy whose
	// Prometheus is slow or unreachable therefore delays only itself, and only
	// until the deadline.
	groups := map[v1.PolicyRef][]int{}
	for i := range list.Items {
		ref := list.Items[i].Spec.PolicyRef
		groups[ref] = append(groups[ref], i)
	}
	p1ctx, cancel := context.WithTimeout(ctx, e.opts.Phase1Deadline)
	defer cancel()
	results := make([]*item, len(list.Items))
	finished := make(chan v1.PolicyRef, len(groups))
	for ref, idxs := range groups {
		go func() {
			e.phase1(p1ctx, &list, idxs, results)
			finished <- ref
		}()
	}
	for range groups {
		ref := <-finished
		var items []*item
		for _, i := range groups[ref] {
			if results[i] != nil {
				items = append(items, results[i])
			}
		}
		e.phase2(ctx, items, e.knownReplicas(&list)[ref])
	}
}

// phase1 prepares the workloads at idxs (all of one policy) with up to
// Workers goroutines. Workloads not started when ctx ends are skipped for this
// Step; they stay due and are retried on the next tick.
func (e *Engine) phase1(ctx context.Context, list *v1.TideWorkloadList, idxs []int, results []*item) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(e.opts.Workers, len(idxs)) {
		wg.Go(func() {
			for i := range jobs {
				results[i] = e.prepare(ctx, &list.Items[i])
			}
		})
	}
	skipped := 0
feed:
	for n, i := range idxs {
		select {
		case jobs <- i:
		case <-ctx.Done():
			for _, j := range idxs[n:] {
				phase1SkippedTotal.WithLabelValues(list.Items[j].Namespace, list.Items[j].Name).Inc()
			}
			skipped = len(idxs) - n
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if skipped > 0 && ctx.Err() != nil {
		logf.Log.WithName("engine").Info("Skipped workloads still waiting for Prometheus when the step deadline passed",
			"policy", list.Items[idxs[0]].Spec.PolicyRef, "skipped", skipped)
	}
}

// prune drops state and metrics of TideWorkloads that no longer exist.
func (e *Engine) prune(list *v1.TideWorkloadList) {
	live := make(map[types.UID]struct{}, len(list.Items))
	for i := range list.Items {
		live[list.Items[i].UID] = struct{}{}
	}
	if e.ov != nil {
		for _, uid := range e.ov.Known() {
			if _, ok := live[uid]; !ok {
				e.ov.Forget(uid)
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for uid, st := range e.states {
		if _, ok := live[uid]; ok {
			continue
		}
		delete(e.states, uid)
		delete(e.snaps, uid)
		e.debounce.Forget(uid)
		for _, p := range e.proms {
			p.col.Forget(string(uid))
		}
		forgetMetrics(st.namespace, st.name)
	}
}

func (e *Engine) stateFor(tw *v1.TideWorkload) *wlState {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.states[tw.UID]
	if st == nil {
		st = &wlState{
			namespace: tw.Namespace, name: tw.Name,
			hw: forecast.NewHoltWinters(forecast.HoltWintersOptions{}),
		}
		// Survive operator restarts: cooldowns keep counting from the recorded times.
		if t := tw.Status.LastScaleUpTime; t != nil {
			st.lastUp = t.Time
		}
		if t := tw.Status.LastScaleDownTime; t != nil {
			st.lastDown = t.Time
		}
		e.states[tw.UID] = st
	}
	return st
}

// knownReplicas returns the last known replica count of every workload,
// grouped by policy, so budgets account for workloads that are not due.
func (e *Engine) knownReplicas(list *v1.TideWorkloadList) map[v1.PolicyRef]map[types.UID]int32 {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[v1.PolicyRef]map[types.UID]int32{}
	for i := range list.Items {
		tw := &list.Items[i]
		if out[tw.Spec.PolicyRef] == nil {
			out[tw.Spec.PolicyRef] = map[types.UID]int32{}
		}
		if st := e.states[tw.UID]; st != nil {
			out[tw.Spec.PolicyRef][tw.UID] = st.replicas
		}
	}
	return out
}

func (e *Engine) querier(url string, timeout time.Duration) (*promEntry, error) {
	if err := e.opts.AllowedPrometheusURLs.Check(url); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultPromTimeout
	}
	timeout = min(timeout, maxPromTimeout)
	key := url + "|" + timeout.String()
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.proms[key]; ok {
		return p, nil
	}
	q, err := e.opts.PromFactory(url, timeout)
	if err != nil {
		return nil, err
	}
	p := &promEntry{q: q, col: NewCollector(q)}
	e.proms[key] = p
	return p, nil
}

// prepare is phase 1 for one workload. It returns nil when the workload is
// skipped (not due, or its policy or target is missing).
func (e *Engine) prepare(ctx context.Context, tw *v1.TideWorkload) *item {
	log := logf.Log.WithName("engine").WithValues("workload", client.ObjectKeyFromObject(tw))
	var pol v1.TidePolicy
	ref := tw.Spec.PolicyRef
	if err := e.c.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &pol); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "Getting policy")
		}
		e.publishUnread(tw)
		return nil
	}
	step, horizon, history, season, window := forecastParams(pol.Spec.Forecasting)
	st := e.stateFor(tw)
	wall := e.clock.Now()
	if !st.lastRun.IsZero() && wall.Before(st.lastRun.Add(step)) {
		// Not due: observed load and capacity ratio are still the last step's reading,
		// which is current within one step, so they stay. Override state can change
		// between steps (an override ends, a proposal expires), so refresh it.
		e.publishOverrideState(tw, wall.Truncate(step))
		return nil
	}

	target, ok := e.fetchTarget(ctx, tw)
	if !ok {
		e.publishUnread(tw)
		return nil
	}
	scale, err := e.scale.Get(ctx, target)
	if err != nil {
		log.Error(err, "Reading scale")
		e.publishUnread(tw)
		return nil
	}
	started := time.Now()
	st.lastRun = wall
	st.replicas = scale.Replicas
	if !st.seeded {
		// A fresh state has no recommendation history; seeding it with the current
		// replicas makes a scale-down wait one stabilization window after a restart.
		st.seeded = true
		st.recs = []TimedReplicas{{T: wall.Truncate(step), Replicas: scale.Replicas}}
	}
	it := &item{
		tw: tw, pol: &pol, target: target, st: st, scale: scale, step: step, horizon: horizon,
		now: wall.Truncate(step), actual: math.NaN(),
	}
	defer func() {
		it.dur = time.Since(started)
		e.publishLiveState(it)
	}()
	it.events, st.events = st.events, nil
	e.consumeAnnotations(ctx, it)
	if e.ov != nil { // decisions recorded by the agent investigator, oldest first
		it.events = append(it.events, e.ov.TakeDecisions(tw.UID)...)
	}
	st.ttr.Observe(it.now, scale.Ready)

	// The controller resyncs selectors only periodically: never act on a target
	// that has since left the policy.
	if !e.stillSelected(ctx, &pol, target) {
		e.held(it, reasonNotSelected)
		return it
	}

	cfg, err := workload.Effective(pol.Spec, pol.Annotations[v1.AnnoPaused] == "true", target.Object, target.Ref.Kind)
	if err != nil {
		e.unavailable(it, reasonInvalidConfig, err.Error())
		return it
	}
	it.cfg, it.cfgOK = cfg, true
	if len(cfg.Warnings) > 0 {
		log.V(1).Info("Ignored annotations", "warnings", cfg.Warnings)
	}
	pe, err := e.querier(pol.Spec.Prometheus.URL, pol.Spec.Prometheus.Timeout.Duration)
	if err != nil {
		e.promUnavailable(it, log, err)
		return it
	}
	if err := pe.q.Ready(ctx); err != nil {
		e.promUnavailable(it, log, err)
		return it
	}
	series, gaps, err := pe.col.Update(ctx, string(tw.UID), cfg.Query, history, step, it.now)
	if err != nil {
		e.promUnavailable(it, log, err)
		return it
	}
	series, _ = series.FillGaps(2)
	if n := len(series.Points); n > 0 {
		it.actual = series.Points[n-1].V
	}

	it.forecasting = metav1.Condition{Type: v1.CondForecasting, Status: metav1.ConditionTrue, Reason: "forecast_ok"}
	if gaps.Healthy() {
		if err := e.runModels(ctx, it, series, season, window); err != nil {
			e.unavailable(it, reasonInvalidConfig, err.Error())
			return it
		}
	} else {
		it.forecasting = condFalse("insufficient_data", "too many gaps in the load series")
	}
	if it.trusted == nil && it.forecasting.Status == metav1.ConditionTrue {
		it.forecasting = condFalse("insufficient_history", "no model produced a forecast")
	}
	it.base = Baseline(BaselineInput{
		Now: it.now, Actual: it.actual, Trusted: it.trusted,
		TimeToReady: st.ttr.P90(e.opts.DefaultTimeToReady), Margin: 2 * step, Config: cfg,
	})
	if !gaps.Healthy() || math.IsNaN(it.actual) {
		// Degraded data may only scale up: never shrink on a partial view.
		it.base.Desired = max(it.base.Desired, scale.Replicas)
	}
	if !it.base.OK {
		e.unavailable(it, reasonNoData, "load series has no data")
		return it
	}
	e.detectTriggers(ctx, it, gaps.Healthy())
	e.releaseOverrides(it, gaps.Healthy())
	e.applyOverride(it)
	e.sampleOverrides(it)
	e.saveSnapshot(it, series)
	it.enforce = true
	e.recordPhase1Metrics(it)
	return it
}

func (e *Engine) fetchTarget(ctx context.Context, tw *v1.TideWorkload) (workload.Target, bool) {
	ref := tw.Spec.TargetRef
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind))
	if err := e.c.Get(ctx, types.NamespacedName{Namespace: tw.Namespace, Name: ref.Name}, obj); err != nil {
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			logf.Log.WithName("engine").Error(err, "Getting target", "workload", client.ObjectKeyFromObject(tw))
		}
		return workload.Target{}, false
	}
	t := workload.Target{Ref: ref, Namespace: tw.Namespace, Object: obj, Policy: tw.Spec.PolicyRef}
	c := meta.FindStatusCondition(tw.Status.Conditions, v1.CondConflict)
	if c == nil {
		// The policy controller has not yet initialized this TideWorkload; it may
		// be in conflict, so do nothing until it says otherwise.
		return workload.Target{}, false
	}
	if c.Status == metav1.ConditionTrue {
		t.Conflict = c.Message
	}
	return t, true
}

// runModels forecasts with every configured model, scores them and picks the
// trusted one. Only models that succeeded this tick are eligible.
func (e *Engine) runModels(ctx context.Context, it *item, series forecast.Series, season, window time.Duration) error {
	spec := it.pol.Spec.Forecasting
	names := spec.Models
	if len(names) == 0 {
		names = defaultModels
	}
	st := it.st
	models, err := forecast.NewRegistry(st.hw, forecast.NewSeasonalNaive()).Get(names)
	if err != nil {
		return err
	}
	sig := [3]time.Duration{it.horizon, it.step, window}
	if st.tracker == nil || st.trackerSig != sig {
		st.tracker, st.trackerSig = forecast.NewTracker(it.horizon, it.step, window), sig
	}
	byName := map[string]*forecast.Forecast{}
	for _, m := range models {
		f, err := m.Forecast(ctx, series, it.horizon, season)
		if err != nil {
			continue
		}
		it.forecasts = append(it.forecasts, f)
		byName[f.Model] = &it.forecasts[len(it.forecasts)-1]
	}
	if !st.lastAligned.Equal(it.now) { // the tracker assumes one Record/Observe per step
		for _, f := range it.forecasts {
			st.tracker.Record(f, it.now)
		}
		st.tracker.Observe(series, it.now)
		st.lastAligned = it.now
	}
	it.scores = st.tracker.Scores()
	if name, ok := st.tracker.Trusted(trustMinSamples); ok && byName[name] != nil {
		it.trusted = byName[name]
	} else {
		it.trusted = byName[seasonalNaiveName]
	}
	return nil
}

// unavailable records a held decision and skips phase 2 for the workload.
func (e *Engine) unavailable(it *item, reason, msg string) {
	it.forecasting = condFalse(reason, msg)
	it.decision = v1.Decision{
		Time: metav1.NewTime(it.now), Source: v1.SourceBaseline,
		Desired: it.scale.Replicas, Final: it.scale.Replicas,
		Verdict: v1.VerdictHeld, Reasons: []string{reason},
	}
}

// promUnavailable records a Prometheus failure. The detailed error may quote
// upstream response bodies, so it goes to the operator log; status gets a
// fixed message (or the allowlist reason when the URL was refused).
func (e *Engine) promUnavailable(it *item, log logr.Logger, err error) {
	if errors.Is(err, prom.ErrURLNotAllowed) {
		e.unavailable(it, reasonURLNotAllowed, msgURLNotAllowed)
		return
	}
	log.Error(err, "Prometheus unavailable")
	e.unavailable(it, reasonMetricsUnavailable, msgPrometheusFailed)
}

// held records a held decision without touching the Forecasting condition.
func (e *Engine) held(it *item, reason string) {
	it.decision = v1.Decision{
		Time: metav1.NewTime(it.now), Source: v1.SourceBaseline,
		Desired: it.scale.Replicas, Final: it.scale.Replicas,
		Verdict: v1.VerdictHeld, Reasons: []string{reason},
	}
}

func condFalse(reason, msg string) metav1.Condition {
	return metav1.Condition{Type: v1.CondForecasting, Status: metav1.ConditionFalse, Reason: reason, Message: msg}
}

func (e *Engine) recordPhase1Metrics(it *item) {
	ns, name := it.tw.Namespace, it.tw.Name
	for _, f := range it.forecasts {
		if n := len(f.Points); n > 0 {
			p := f.Points[n-1]
			forecastGauge.WithLabelValues(f.Model, "point", ns, name).Set(p.Point)
			forecastGauge.WithLabelValues(f.Model, "lower", ns, name).Set(p.Lower)
			forecastGauge.WithLabelValues(f.Model, "upper", ns, name).Set(p.Upper)
		}
	}
	for _, s := range it.scores {
		forecastErrorGauge.WithLabelValues(s.Model, s.Lead.String(), ns, name).Set(s.SMAPE)
	}
	if capacity := float64(it.scale.Ready) * it.cfg.TargetPerReplica; capacity > 0 && !math.IsNaN(it.actual) {
		capacityRatioGauge.WithLabelValues(ns, name).Set(it.actual / capacity)
	}
	if !math.IsNaN(it.actual) {
		observedLoadGauge.WithLabelValues(ns, name).Set(it.actual)
	}
}

// publishLiveState refreshes the gauges that must track reality on every tick,
// including ticks that end early (Prometheus down, no data, invalid config).
// Without a reading, observed load and capacity ratio are deleted rather than
// left at their last value: a stale line looks healthy and a stale ratio keeps
// the capacity alert firing. Grafana draws a gap and PromQL treats the series
// as absent.
func (e *Engine) publishLiveState(it *item) {
	if math.IsNaN(it.actual) {
		dropLoadGauges(it.tw)
	}
	e.publishOverrideState(it.tw, it.now)
}

// publishUnread is publishLiveState for ticks that end before an item exists
// (policy missing, target or scale unreadable): there is no reading this tick.
func (e *Engine) publishUnread(tw *v1.TideWorkload) {
	dropLoadGauges(tw)
	e.publishOverrideState(tw, e.clock.Now())
}

func dropLoadGauges(tw *v1.TideWorkload) {
	observedLoadGauge.DeleteLabelValues(tw.Namespace, tw.Name)
	capacityRatioGauge.DeleteLabelValues(tw.Namespace, tw.Name)
}

// publishOverrideState sets the override and pending-approval gauges from the store.
func (e *Engine) publishOverrideState(tw *v1.TideWorkload, now time.Time) {
	if e.ov == nil {
		return
	}
	_, pend, _ := e.ov.Snapshot(tw.UID)
	minRep, top := e.ov.Active(tw.UID, now)
	var endT time.Time
	if top != nil {
		endT = top.End.Time
	}
	recordOverrideMetrics(tw.Namespace, tw.Name, minRep, endT, top != nil, len(pend))
}
