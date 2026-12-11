package llm

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tidewatch_llm_requests_total",
		Help: "LLM provider requests by provider, model and outcome (ok|error).",
	}, []string{"provider", "model", "outcome"})
	requestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tidewatch_llm_request_duration_seconds",
		Help:    "Wall time of one LLM provider request.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120},
	}, []string{"provider", "model"})

	registerOnce sync.Once
)

// instrumented records a request count and duration around every Turn, so
// every provider (anthropic, openai) is covered in one place.
type instrumented struct{ Provider }

// Instrument wraps p so its requests are counted and timed in the
// controller-runtime metrics registry. A nil p stays nil.
func Instrument(p Provider) Provider {
	if p == nil {
		return nil
	}
	registerOnce.Do(func() { ctrlmetrics.Registry.MustRegister(requestsTotal, requestDuration) })
	return instrumented{p}
}

func (i instrumented) Turn(ctx context.Context, req TurnRequest) (TurnResponse, error) {
	start := time.Now()
	resp, err := i.Provider.Turn(ctx, req)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	requestsTotal.WithLabelValues(i.Name(), i.Model(), outcome).Inc()
	requestDuration.WithLabelValues(i.Name(), i.Model()).Observe(time.Since(start).Seconds())
	return resp, err
}
