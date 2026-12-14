// Package prom queries Prometheus for load history.
package prom

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/api"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/aayushsss1/tidewatch/pkg/forecast"
)

// ErrMultipleSeries is returned when a load query yields more than one series.
var ErrMultipleSeries = errors.New("load query must return exactly one series")

// Querier reads load series from Prometheus.
type Querier interface {
	// RangeSeries runs a range query that must yield ≤1 series; samples are aligned to step, missing steps are NaN.
	RangeSeries(ctx context.Context, query string, start, end time.Time, step time.Duration) (forecast.Series, error)
	Ready(ctx context.Context) error
}

type querier struct {
	client  api.Client
	api     promv1.API
	timeout time.Duration
}

// MaxResponseBytes caps how much of a Prometheus response is read. The client
// library buffers a whole body before decoding it, so without a cap a hostile
// or overloaded server could exhaust the operator's memory.
const MaxResponseBytes = 16 << 20

// ErrResponseTooLarge is returned when a response exceeds MaxResponseBytes.
var ErrResponseTooLarge = errors.New("prometheus response exceeds the size limit")

// New returns a Querier for the Prometheus at url; each call is bounded by timeout.
func New(url string, timeout time.Duration) (Querier, error) {
	return NewWithAllowlist(url, timeout, nil)
}

// NewWithAllowlist is New with every outgoing request, redirect hops included,
// checked against allow (nil allows any URL) and every response size-limited.
func NewWithAllowlist(url string, timeout time.Duration, allow *Allowlist) (Querier, error) {
	rt := &guardedTransport{base: api.DefaultRoundTripper, allow: allow}
	c, err := api.NewClient(api.Config{Address: url, RoundTripper: rt})
	if err != nil {
		return nil, fmt.Errorf("creating prometheus client: %w", err)
	}
	return &querier{client: c, api: promv1.NewAPI(c), timeout: timeout}, nil
}

func (q *querier) RangeSeries(
	ctx context.Context, query string, start, end time.Time, step time.Duration,
) (forecast.Series, error) {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()

	val, _, err := q.api.QueryRange(ctx, query, promv1.Range{Start: start, End: end, Step: step})
	if err != nil {
		return forecast.Series{}, fmt.Errorf("prometheus range query: %w", err)
	}
	m, ok := val.(model.Matrix)
	if !ok {
		return forecast.Series{}, fmt.Errorf("unexpected prometheus result type %s", val.Type())
	}
	if len(m) > 1 {
		return forecast.Series{}, fmt.Errorf("%w, got %d", ErrMultipleSeries, len(m))
	}

	n := int(end.Sub(start)/step) + 1
	out := forecast.Series{Step: step, Points: make([]forecast.Point, max(n, 0))}
	for i := range out.Points {
		out.Points[i] = forecast.Point{T: start.Add(time.Duration(i) * step), V: math.NaN()}
	}
	if len(m) == 0 {
		return out, nil
	}
	for _, s := range m[0].Values {
		off := s.Timestamp.Time().Sub(start)
		i := int((off + step/2).Truncate(step) / step)
		if off+step/2 < 0 || i >= n {
			continue
		}
		if v := float64(s.Value); !math.IsNaN(v) && !math.IsInf(v, 0) {
			out.Points[i].V = v // non-finite samples stay NaN (missing)
		}
	}
	return out, nil
}

func (q *querier) Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.client.URL("/-/ready", nil).String(), nil)
	if err != nil {
		return err
	}
	resp, _, err := q.client.Do(ctx, req)
	if err != nil {
		return fmt.Errorf("prometheus not ready: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("prometheus not ready: status %d", resp.StatusCode)
	}
	return nil
}

// guardedTransport enforces the allowlist on every request the HTTP client
// makes (the client calls RoundTrip once per redirect hop) and caps response size.
type guardedTransport struct {
	base  http.RoundTripper
	allow *Allowlist
}

func (t *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.allow.Check(req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > MaxResponseBytes {
		_ = resp.Body.Close()
		return nil, ErrResponseTooLarge
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: MaxResponseBytes}
	return resp, nil
}

type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, ErrResponseTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1] // read one byte past the cap to detect overflow
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n, ErrResponseTooLarge
	}
	return n, err
}
