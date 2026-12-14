package engine

import (
	"context"
	"math"
	"strings"
	"time"
	"unicode"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
	"github.com/aayushsss1/tidewatch/internal/overrides"
)

const defaultApprover = "kubectl"

// maxApproverLen caps the approver name (bytes) taken from an approve or
// reject annotation. 253 is the longest Kubernetes name we expect (a DNS
// subdomain); a Kubernetes username is normally far shorter.
const maxApproverLen = 253

// syncOverrides runs once per Step before phase 1: it restores unknown
// workloads from status (so a failover resumes where the last leader stopped),
// expires approvals and overrides, and queues the resulting decisions on each
// workload's state for its next status write.
func (e *Engine) syncOverrides(list *v1.TideWorkloadList) {
	if e.ov == nil {
		return
	}
	for i := range list.Items {
		e.ov.Restore(list.Items[i].UID, list.Items[i].Status)
	}
	now := e.clock.Now()
	expired, _ := e.ov.Expire(now)
	if len(expired) == 0 {
		return
	}
	for i := range list.Items {
		tw := &list.Items[i]
		pend := expired[tw.UID]
		if len(pend) == 0 {
			continue
		}
		// Queued on the engine, not on the workload's state: a pass for the same
		// workload may be running in the background and owns that state. prepare
		// takes the queue at the start of the workload's next evaluation.
		e.mu.Lock()
		for _, p := range pend {
			e.expired[tw.UID] = append(e.expired[tw.UID], v1.Decision{
				Time: metav1.NewTime(now), Source: v1.SourceAgent, IncidentID: p.IncidentID,
				Desired: p.Override.MinReplicas, Final: tw.Status.CurrentReplicas, Verdict: v1.VerdictExpired,
			})
		}
		e.mu.Unlock()
	}
}

// takeExpired returns and clears the expiry decisions queued for a workload.
func (e *Engine) takeExpired(uid types.UID) []v1.Decision {
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.expired[uid]
	delete(e.expired, uid)
	return d
}

// splitApproval parses an annotation value "<incidentID>@<who>". Control and format
// characters (Cc, Cf) are removed from who. ok is false when who exceeds
// maxApproverLen, which callers treat like any other malformed annotation.
func splitApproval(v string) (incident, who string, ok bool) {
	incident, who, _ = strings.Cut(strings.TrimSpace(v), "@")
	who = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, who)
	if len(who) > maxApproverLen {
		return incident, "", false
	}
	if who == "" {
		who = defaultApprover
	}
	return incident, who, true
}

// consumeAnnotations applies and removes the approve/reject annotations of a
// workload. Annotations are removed with a metadata merge patch; status stays
// owned by the status writer.
func (e *Engine) consumeAnnotations(ctx context.Context, it *item) {
	tw := it.tw
	approve, hasApprove := tw.Annotations[v1.AnnoApprove]
	reject, hasReject := tw.Annotations[v1.AnnoReject]
	if e.ov == nil || (!hasApprove && !hasReject) {
		return
	}
	log := logf.Log.WithName("engine").WithValues("workload", client.ObjectKeyFromObject(tw))
	at := metav1.NewTime(it.now)
	current := it.scale.Replicas
	event := func(incident string, min int32, v v1.Verdict) {
		it.events = append(it.events, v1.Decision{
			Time: at, Source: v1.SourceAgent, IncidentID: incident,
			Desired: min, Final: current, Verdict: v,
		})
	}

	if hasApprove {
		incident, who, ok := splitApproval(approve)
		if !ok {
			log.Info("Approval ignored: approver name too long", "max", maxApproverLen)
		} else {
			switch verdict := e.ov.Approve(incident, tw.UID, who, e.clock.Now()); verdict {
			case v1.VerdictApplied:
				ovs, _, _ := e.ov.Snapshot(tw.UID)
				for _, o := range ovs {
					if o.IncidentID == incident {
						event(incident, o.MinReplicas, v1.VerdictApplied)
					}
				}
			case v1.VerdictExpired, v1.VerdictSuperseded:
				event(incident, 0, verdict)
			default:
				log.Info("Approval for an unknown incident ignored", "incident", incident)
			}
		}
	}
	if hasReject {
		incident, who, ok := splitApproval(reject)
		if !ok {
			log.Info("Rejection ignored: approver name too long", "max", maxApproverLen)
		} else if e.ov.Reject(incident, tw.UID, who) {
			event(incident, 0, v1.VerdictRejected)
		}
	}

	patched := tw.DeepCopy()
	delete(patched.Annotations, v1.AnnoApprove)
	delete(patched.Annotations, v1.AnnoReject)
	if err := e.c.Patch(ctx, patched, client.MergeFrom(tw)); err != nil {
		log.Error(err, "Removing approval annotations")
	}
}

// applyOverride lifts the baseline to the active override's floor. It never
// lowers: the baseline is what the forecast wants, the override only raises it.
func (e *Engine) applyOverride(it *item) {
	it.baselineReplicas = it.base.Desired
	if e.ov == nil {
		return
	}
	if m, o := e.ov.Active(it.tw.UID, it.now); o != nil && m > it.base.Desired {
		it.base.Desired = m
		it.override = o
	}
}

// track accumulates the samples of one override until it can be scored.
type track struct {
	ov      v1.Override
	samples []overrides.Sample
}

func overrideKey(o v1.Override) string { return o.ID + "/" + o.IncidentID }

// sampleOverrides records one sample per override active at it.now and scores
// the overrides whose window plus forecast horizon has passed. Samples are
// kept in memory only: an override in flight across a failover is not scored.
func (e *Engine) sampleOverrides(it *item) {
	if e.ov == nil {
		return
	}
	st, uid := it.st, it.tw.UID
	baselineOnlyGauge.WithLabelValues(it.tw.Namespace, it.tw.Name).Set(float64(it.baselineReplicas))

	ovs, _, _ := e.ov.Snapshot(uid)
	var active []*track
	for _, o := range ovs {
		if o.Start.After(it.now) || !o.End.After(it.now) {
			continue
		}
		if st.tracks == nil {
			st.tracks = map[string]*track{}
		}
		k := overrideKey(o)
		if st.tracks[k] == nil {
			st.tracks[k] = &track{ov: o}
		}
		active = append(active, st.tracks[k])
	}
	unit := it.cfg.TargetPerReplica * it.cfg.Headroom
	if unit > 0 && !math.IsNaN(it.actual) {
		s := overrides.Sample{
			T: it.now, Load: it.actual,
			CapacityReady:    float64(it.scale.Ready) * unit,
			BaselineCapacity: float64(it.baselineReplicas) * unit,
			Replicas:         it.scale.Replicas,
			NeededReplicas:   int32(math.Ceil(it.actual / unit)), //nolint:gosec // bounded by load/target
		}
		for _, t := range active {
			t.samples = append(t.samples, s)
		}
	}

	for k, t := range st.tracks {
		if it.now.Before(t.ov.End.Add(it.horizon)) {
			continue
		}
		out := overrides.Score(t.samples, t.ov, it.step)
		out.ScoredAt = metav1.NewTime(it.now)
		e.ov.AddOutcome(uid, v1.RecentOutcome{
			IncidentID: t.ov.IncidentID, Time: metav1.NewTime(it.now), Verdict: v1.VerdictApplied,
			MinReplicas: t.ov.MinReplicas, Outcome: &out,
		})
		outcomeTotal.WithLabelValues(outcomeLabel(out)).Inc()
		delete(st.tracks, k)
	}
}

func outcomeLabel(o v1.Outcome) string {
	switch {
	case o.Timely == nil:
		return "unneeded"
	case *o.Timely:
		return "timely"
	}
	return "late"
}

const (
	// releaseAfter is both the minimum age of an override and the length of the
	// run of ticks with the baseline below the override's floor that releases it.
	releaseAfter  = 10 * time.Minute
	reasonRelease = "early_release"
	// peakFraction of the floor's capacity the load must reach to count as the event having happened.
	peakFraction = 0.7
)

// releaseTrack is the early-release state of one override.
type releaseTrack struct {
	peakSeen bool
	since    time.Time // start of the current run with the baseline below the floor; zero if none
}

// releaseOverrides ends an active override early once the event it covers has
// happened (a healthy sample reached peakFraction of the floor's capacity) and
// the pre-override baseline, lookahead included, has stayed below the floor for
// releaseAfter, with the override at least releaseAfter old. Before the event a
// prescale is intentionally above baseline and is never released. Degraded data
// (NaN or unhealthy) resets the run. It runs before applyOverride, so
// it.base.Desired is still the baseline alone.
func (e *Engine) releaseOverrides(it *item, healthy bool) {
	if e.ov == nil {
		return
	}
	st, uid := it.st, it.tw.UID
	ovs, _, _ := e.ov.Snapshot(uid)
	unit := it.cfg.TargetPerReplica * it.cfg.Headroom
	good := healthy && unit > 0 && !math.IsNaN(it.actual)

	live := map[string]bool{}
	for _, o := range ovs {
		if o.Start.After(it.now) || !o.End.After(it.now) {
			continue
		}
		k := overrideKey(o)
		live[k] = true
		if st.rel == nil {
			st.rel = map[string]*releaseTrack{}
		}
		rt := st.rel[k]
		if rt == nil {
			rt = &releaseTrack{}
			st.rel[k] = rt
		}
		if good && it.actual >= peakFraction*float64(o.MinReplicas)*unit {
			rt.peakSeen = true
		}
		if !good || !rt.peakSeen || it.base.Desired >= o.MinReplicas {
			rt.since = time.Time{}
			continue
		}
		if rt.since.IsZero() {
			rt.since = it.now
		}
		if it.now.Sub(o.Start.Time) < releaseAfter || it.now.Sub(rt.since) < releaseAfter {
			continue
		}
		if !e.ov.Release(uid, o.ID, it.now) {
			continue
		}
		delete(st.rel, k)
		if t := st.tracks[k]; t != nil {
			t.ov.End = metav1.NewTime(it.now) // score the shortened window
		}
		it.events = append(it.events, v1.Decision{
			Time: metav1.NewTime(it.now), Source: v1.SourceAgent, IncidentID: o.IncidentID,
			Desired: o.MinReplicas, Final: it.scale.Replicas, Verdict: v1.VerdictExpired,
			Reasons: []string{reasonRelease},
		})
	}
	for k := range st.rel {
		if !live[k] {
			delete(st.rel, k)
		}
	}
}
