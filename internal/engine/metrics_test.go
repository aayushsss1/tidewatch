package engine

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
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
