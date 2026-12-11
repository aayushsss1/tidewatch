package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeProv struct{ err error }

func (fakeProv) Name() string  { return "fake" }
func (fakeProv) Model() string { return "m1" }
func (f fakeProv) Turn(context.Context, TurnRequest) (TurnResponse, error) {
	return TurnResponse{}, f.err
}

func TestInstrumentCountsOutcomes(t *testing.T) {
	if Instrument(nil) != nil {
		t.Fatal("nil provider must stay nil")
	}
	ok, bad := Instrument(fakeProv{}), Instrument(fakeProv{err: errors.New("boom")})
	okBefore := testutil.ToFloat64(requestsTotal.WithLabelValues("fake", "m1", "ok"))
	badBefore := testutil.ToFloat64(requestsTotal.WithLabelValues("fake", "m1", "error"))
	_, _ = ok.Turn(context.Background(), TurnRequest{})
	_, err := bad.Turn(context.Background(), TurnRequest{})
	if err == nil {
		t.Fatal("error must pass through")
	}
	if got := testutil.ToFloat64(requestsTotal.WithLabelValues("fake", "m1", "ok")) - okBefore; got != 1 {
		t.Errorf("ok delta = %v", got)
	}
	if got := testutil.ToFloat64(requestsTotal.WithLabelValues("fake", "m1", "error")) - badBefore; got != 1 {
		t.Errorf("error delta = %v", got)
	}
	if n := testutil.CollectAndCount(requestDuration); n != 1 {
		t.Errorf("duration series = %d, want 1", n)
	}
}
