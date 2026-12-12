package engine

import (
	"cmp"
	"context"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
)

// phase2 enforces guardrails for one policy: scale-downs first, then
// scale-ups by descending Desired/Current, ties by name.
func (e *Engine) phase2(ctx context.Context, items []*item, known map[types.UID]int32) {
	var total int32
	for _, n := range known {
		total += n
	}
	var enforced []*item
	for _, it := range items {
		if it.enforce {
			enforced = append(enforced, it)
		} else {
			e.finish(ctx, it)
		}
	}
	slices.SortFunc(enforced, func(a, b *item) int {
		ad, bd := a.base.Desired < a.scale.Replicas, b.base.Desired < b.scale.Replicas
		if ad != bd {
			if ad {
				return -1
			}
			return 1
		}
		ra := float64(a.base.Desired) / float64(max(a.scale.Replicas, 1))
		rb := float64(b.base.Desired) / float64(max(b.scale.Replicas, 1))
		return cmp.Or(cmp.Compare(rb, ra), strings.Compare(a.tw.Name, b.tw.Name))
	})
	for _, it := range enforced {
		uid := it.tw.UID
		e.decide(ctx, it, total-known[uid])
		total += it.decision.Final - known[uid]
		known[uid] = it.decision.Final
		it.st.replicas = it.decision.Final
		e.finish(ctx, it)
	}
}

// decide runs Enforce and applies its result to the workload and its state.
func (e *Engine) decide(ctx context.Context, it *item, others int32) {
	st := it.st
	mode := it.pol.Spec.Mode
	if mode == "" {
		mode = v1.ModeShadow
	}
	rails := it.pol.Spec.Guardrails
	res := Enforce(EnforceInput{
		Now: it.now, Desired: it.base.Desired, Config: it.cfg, Rails: rails, Mode: mode,
		DryRun: e.opts.DryRun, Conflict: it.target.Conflict,
		State: EnforceState{
			Current: it.scale.Replicas, LastApplied: st.lastApplied,
			LastScaleUp: st.lastUp, LastScaleDown: st.lastDown,
			Recommendations: st.recs, OthersTotal: others,
		},
	})
	it.decision, it.budget = res.Decision, res.BudgetLimited
	if it.override != nil {
		it.decision.Source, it.decision.IncidentID = v1.SourceAgent, it.override.IncidentID
	}

	st.recs = append(st.recs, TimedReplicas{T: it.now, Replicas: it.base.Desired})
	cutoff := it.now.Add(-rails.ScaleDown.StabilizationWindow.Duration)
	st.recs = slices.DeleteFunc(st.recs, func(r TimedReplicas) bool { return r.T.Before(cutoff) })

	st.externalChange = res.ExternalChange
	if res.ExternalChange {
		st.lastUp, st.lastDown = it.now, it.now
		st.lastApplied = new(it.scale.Replicas)
	}
	if !res.Apply {
		return
	}
	if err := e.scale.Set(ctx, it.target, res.Final); err != nil {
		log := logf.Log.WithName("engine").WithValues("workload", client.ObjectKeyFromObject(it.tw))
		if apierrors.IsNotFound(err) {
			// The target vanished mid-tick; the next tick drops the workload.
			log.V(1).Info("Scale target not found", "error", err.Error())
			it.skipStatus = true
		} else {
			log.Error(err, "Scaling target")
		}
		it.decision.Verdict, it.decision.Final = v1.VerdictHeld, it.scale.Replicas
		it.decision.Reasons = append(it.decision.Reasons, reasonScaleFailed)
		return
	}
	st.lastApplied = new(res.Final)
	if res.Final > it.scale.Replicas {
		st.lastUp = it.now
		st.ttr.ScaledUp(it.now, res.Final)
	} else {
		st.lastDown = it.now
	}
}

// finish records metrics for the decision and writes status when due.
func (e *Engine) finish(ctx context.Context, it *item) {
	d := it.decision
	decisionsTotal.WithLabelValues(string(d.Source), string(d.Verdict), it.tw.Namespace, it.tw.Name).Inc()
	if isBlocked(d, it.cfg.MinReplicas, it.cfg.MaxReplicas, it.cfgOK) {
		blockedDecisionsTotal.WithLabelValues(it.tw.Namespace, it.tw.Name).Inc()
	}
	desiredReplicasGauge.WithLabelValues(it.tw.Namespace, it.tw.Name).Set(float64(d.Desired))
	if !it.skipStatus {
		e.writeStatus(ctx, it)
	}
	stepDuration.WithLabelValues(it.tw.Namespace, it.tw.Name).Observe(it.dur.Seconds())
}

// isBlocked reports a decision that held although the workload needs a change:
// the guardrails, an HPA conflict or a failed scale write kept Final away from Desired. A hold
// where Desired already equals the current count is the steady state, not blocked.
// A deliberate pause is not counted either.
func isBlocked(d v1.Decision, minRep, maxRep int32, bounded bool) bool {
	if d.Verdict != v1.VerdictHeld && d.Verdict != v1.VerdictRejected {
		return false
	}
	want := d.Desired
	if bounded {
		// A workload pinned at minReplicas or maxReplicas holds at the bound while the raw
		// desired count lies outside it. That is the policy working, not a blocked change.
		want = min(max(want, minRep), maxRep)
	}
	return want != d.Final && !slices.Contains(d.Reasons, reasonPaused)
}
