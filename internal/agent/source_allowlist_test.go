package agent

import (
	"errors"
	"testing"
	"time"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
	"github.com/aayushsss1/tidewatch/pkg/prom"
)

func TestSourceQuerierHonoursAllowlist(t *testing.T) {
	allow, err := prom.ParseAllowlist("http://prom.monitoring.svc:9090")
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	s := &source{
		allow: allow,
		pol:   &v1.TidePolicy{Spec: v1.TidePolicySpec{Prometheus: v1.PrometheusSpec{URL: "http://169.254.169.254"}}},
		factory: func(string, time.Duration) (prom.Querier, error) {
			built++
			return nil, nil
		},
	}
	if _, err := s.querier(); !errors.Is(err, prom.ErrURLNotAllowed) {
		t.Fatalf("querier() error = %v, want ErrURLNotAllowed", err)
	}
	if built != 0 {
		t.Fatal("the factory ran for a disallowed URL")
	}
}
