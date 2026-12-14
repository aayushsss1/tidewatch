package engine

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	wlLabels = []string{"namespace", "workload"}

	forecastGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_forecast",
		Help: "Forecast load at the horizon point, by model and bound (point|lower|upper).",
	}, append([]string{"model", "bound"}, wlLabels...))
	forecastErrorGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_forecast_error",
		Help: "Windowed sMAPE of a model at a lead time.",
	}, append([]string{"model", "lead"}, wlLabels...))
	capacityRatioGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_capacity_ratio",
		Help: "Load divided by ready replicas times target per replica.",
	}, wlLabels)
	desiredReplicasGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_desired_replicas",
		Help: "Replicas the baseline wants before guardrails.",
	}, wlLabels)
	decisionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tidewatch_decisions_total",
		Help: "Scaling decisions by source and verdict.",
	}, append([]string{"source", "verdict"}, wlLabels...))
	blockedDecisionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tidewatch_blocked_decisions_total",
		Help: "Decisions held although the desired replica count differs from the current one (a guardrail or a failed write blocked a needed change). No-op holds are not counted.",
	}, wlLabels)
	baselineOnlyGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_baseline_only_replicas",
		Help: "Replicas the baseline wanted before any agent override, the ghost series to plot against desired.",
	}, wlLabels)
	outcomeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tidewatch_decision_outcome_total",
		Help: "Scored agent overrides by outcome (timely|late|unneeded).",
	}, []string{"outcome"})
	stepDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tidewatch_step_duration_seconds",
		Help:    "Time spent evaluating one workload in a tick.",
		Buckets: prometheus.DefBuckets,
	}, wlLabels)

	observedLoadGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_observed_load",
		Help: "Load the engine read from Prometheus at its last evaluation, in the units of the load query (same as tidewatch_forecast).",
	}, wlLabels)
	overrideActiveGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_override_active",
		Help: "1 while an agent override covers now for the workload, else 0.",
	}, wlLabels)
	overrideReplicasGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_override_replicas",
		Help: "Replica floor of the active override (0 when none).",
	}, wlLabels)
	overrideExpiryGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_override_expiry_timestamp_seconds",
		Help: "Unix time the active override ends (0 when none).",
	}, wlLabels)
	pendingApprovalsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tidewatch_agent_pending_approvals",
		Help: "Manual-mode proposals awaiting approval, per workload (sum by namespace for a namespace total).",
	}, wlLabels)

	phase1SkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tidewatch_phase1_skipped_total",
		Help: "Workloads skipped in a tick because their policy's Prometheus data was still pending when the step deadline passed.",
	}, wlLabels)

	registerOnce sync.Once
)

func registerMetrics() {
	registerOnce.Do(func() {
		ctrlmetrics.Registry.MustRegister(
			forecastGauge, forecastErrorGauge, capacityRatioGauge,
			desiredReplicasGauge, decisionsTotal, blockedDecisionsTotal, stepDuration, baselineOnlyGauge, outcomeTotal,
			observedLoadGauge, overrideActiveGauge, overrideReplicasGauge, overrideExpiryGauge, pendingApprovalsGauge, phase1SkippedTotal,
		)
	})
}

// forgetMetrics drops every series of a workload that no longer exists.
func forgetMetrics(namespace, workload string) {
	m := prometheus.Labels{"namespace": namespace, "workload": workload}
	forecastGauge.DeletePartialMatch(m)
	forecastErrorGauge.DeletePartialMatch(m)
	capacityRatioGauge.DeletePartialMatch(m)
	desiredReplicasGauge.DeletePartialMatch(m)
	decisionsTotal.DeletePartialMatch(m)
	blockedDecisionsTotal.DeletePartialMatch(m)
	stepDuration.DeletePartialMatch(m)
	baselineOnlyGauge.DeletePartialMatch(m)
	observedLoadGauge.DeletePartialMatch(m)
	overrideActiveGauge.DeletePartialMatch(m)
	overrideReplicasGauge.DeletePartialMatch(m)
	overrideExpiryGauge.DeletePartialMatch(m)
	pendingApprovalsGauge.DeletePartialMatch(m)
	phase1SkippedTotal.DeletePartialMatch(m)
}

// recordOverrideMetrics publishes the override state of one workload.
func recordOverrideMetrics(ns, name string, replicas int32, end time.Time, active bool, pending int) {
	a, r, x := 0.0, 0.0, 0.0
	if active {
		a, r, x = 1, float64(replicas), float64(end.Unix())
	}
	overrideActiveGauge.WithLabelValues(ns, name).Set(a)
	overrideReplicasGauge.WithLabelValues(ns, name).Set(r)
	overrideExpiryGauge.WithLabelValues(ns, name).Set(x)
	pendingApprovalsGauge.WithLabelValues(ns, name).Set(float64(pending))
}
