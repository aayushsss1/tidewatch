package engine

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
)

func TestOverrideMetrics(t *testing.T) {
	end := time.Unix(1_700_000_000, 0)
	recordOverrideMetrics("shop", "frontend-deploy", 6, end, true, 2)
	if v := testutil.ToFloat64(overrideActiveGauge.WithLabelValues("shop", "frontend-deploy")); v != 1 {
		t.Errorf("active = %v", v)
	}
	if v := testutil.ToFloat64(overrideReplicasGauge.WithLabelValues("shop", "frontend-deploy")); v != 6 {
		t.Errorf("replicas = %v", v)
	}
	if v := testutil.ToFloat64(overrideExpiryGauge.WithLabelValues("shop", "frontend-deploy")); v != 1_700_000_000 {
		t.Errorf("expiry = %v", v)
	}
	if v := testutil.ToFloat64(pendingApprovalsGauge.WithLabelValues("shop", "frontend-deploy")); v != 2 {
		t.Errorf("pending = %v", v)
	}
	recordOverrideMetrics("shop", "frontend-deploy", 0, time.Time{}, false, 0)
	for _, g := range []float64{
		testutil.ToFloat64(overrideActiveGauge.WithLabelValues("shop", "frontend-deploy")),
		testutil.ToFloat64(overrideReplicasGauge.WithLabelValues("shop", "frontend-deploy")),
		testutil.ToFloat64(overrideExpiryGauge.WithLabelValues("shop", "frontend-deploy")),
		testutil.ToFloat64(pendingApprovalsGauge.WithLabelValues("shop", "frontend-deploy")),
	} {
		if g != 0 {
			t.Errorf("gauge not reset: %v", g)
		}
	}
}

func TestForgetMetricsDropsNewSeries(t *testing.T) {
	observedLoadGauge.WithLabelValues("ns1", "w1").Set(42)
	if v := testutil.ToFloat64(observedLoadGauge.WithLabelValues("ns1", "w1")); v != 42 {
		t.Fatalf("observed load = %v", v)
	}
	recordOverrideMetrics("ns1", "w1", 3, time.Unix(1, 0), true, 1)
	before := map[string]int{
		"observed": testutil.CollectAndCount(observedLoadGauge), "active": testutil.CollectAndCount(overrideActiveGauge),
		"replicas": testutil.CollectAndCount(overrideReplicasGauge), "expiry": testutil.CollectAndCount(overrideExpiryGauge),
		"pending": testutil.CollectAndCount(pendingApprovalsGauge),
	}
	forgetMetrics("ns1", "w1")
	after := map[string]int{
		"observed": testutil.CollectAndCount(observedLoadGauge), "active": testutil.CollectAndCount(overrideActiveGauge),
		"replicas": testutil.CollectAndCount(overrideReplicasGauge), "expiry": testutil.CollectAndCount(overrideExpiryGauge),
		"pending": testutil.CollectAndCount(pendingApprovalsGauge),
	}
	for k, b := range before {
		if after[k] != b-1 {
			t.Errorf("%s: series %d -> %d, want one fewer", k, b, after[k])
		}
	}
}

func TestIsBlocked(t *testing.T) {
	cases := []struct {
		name string
		d    v1.Decision
		want bool
	}{
		{"pinned at minReplicas", v1.Decision{Verdict: v1.VerdictHeld, Desired: 1, Final: 3, Reasons: []string{reasonBounds}}, false},
		{"pinned at maxReplicas", v1.Decision{Verdict: v1.VerdictHeld, Desired: 90, Final: 10, Reasons: []string{reasonBounds}}, false},
		{"steady state hold", v1.Decision{Verdict: v1.VerdictHeld, Desired: 4, Final: 4}, false},
		{"scale-up held by a guardrail", v1.Decision{Verdict: v1.VerdictHeld, Desired: 8, Final: 4, Reasons: []string{reasonCooldown}}, true},
		{"failed write", v1.Decision{Verdict: v1.VerdictHeld, Desired: 8, Final: 4, Reasons: []string{reasonScaleFailed}}, true},
		{"conflict rejection with a needed change", v1.Decision{Verdict: v1.VerdictRejected, Desired: 8, Final: 4}, true},
		{"conflict rejection, nothing needed", v1.Decision{Verdict: v1.VerdictRejected, Desired: 4, Final: 4}, false},
		{"deliberate pause", v1.Decision{Verdict: v1.VerdictHeld, Desired: 8, Final: 4, Reasons: []string{reasonPaused}}, false},
		{"applied", v1.Decision{Verdict: v1.VerdictApplied, Desired: 8, Final: 8}, false},
		{"shadow", v1.Decision{Verdict: v1.VerdictShadow, Desired: 8, Final: 8}, false},
	}
	for _, c := range cases {
		if got := isBlocked(c.d, 3, 10, true); got != c.want {
			t.Errorf("%s: isBlocked = %v, want %v", c.name, got, c.want)
		}
	}
}

// A workload held at a bound by the real enforcer must not count as blocked.
func TestIsBlocked_PinnedAtBoundsThroughEnforce(t *testing.T) {
	for _, c := range []struct {
		name            string
		current, wanted int32
	}{
		{"pinned at min", 3, 1},
		{"pinned at max", 10, 40},
	} {
		in := enfIn(c.current, c.wanted)
		in.Config.MinReplicas, in.Config.MaxReplicas = 3, 10
		d := Enforce(in).Decision
		if d.Verdict != v1.VerdictHeld {
			t.Fatalf("%s: verdict %s, want held", c.name, d.Verdict)
		}
		if isBlocked(d, 3, 10, true) {
			t.Errorf("%s: counted as blocked: %+v", c.name, d)
		}
	}
}
