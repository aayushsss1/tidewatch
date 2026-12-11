package agent

import (
	"encoding/json"
	"slices"

	"github.com/aayushsss1/tidewatch/internal/signal"
	"github.com/aayushsss1/tidewatch/pkg/llm"
)

// Ablations switch off one input of the agent at a time. They exist for the simulator's
// ablation study ("which input earns its keep?") and are never set by the operator: the
// zero value is production behavior, byte for byte. Each flag removes the input from the
// agent's view only; the world (the engine, the recorded episodes, the policy's notes) is
// unchanged.
type Ablations struct {
	// NoNotes hides the policy's ops notes. The get_ops_notes tool is removed, and
	// ContextDue triggers, whose detail is the note text and whose time and multiplier
	// come from the note, are dropped before they reach the runner. So the agent learns
	// nothing from a note, neither its text nor that an event is due. It is only woken by
	// the signals that do not read notes (forecast breach, anomaly, model disagreement,
	// workload change, over-provisioning).
	NoNotes bool
	// NoTrackRecords drops each model's recent accuracy (sMAPE and interval coverage)
	// from the forecast tools. The forecasts themselves remain.
	NoTrackRecords bool
	// NoMemory removes the find_similar_episodes tool and the episodeRefs field of propose_scaling. Episodes are still recorded.
	NoMemory bool
	// NoGrouping investigates every workload's incident alone: triggers of different
	// workloads never join one incident (no time window, no lagged correlation, no storm
	// mode), so each investigation sees one workload and cannot propose floors for others.
	NoGrouping bool
}

// Tool names the ablations remove.
const (
	toolOpsNotes   = "get_ops_notes"
	toolSimilarEps = "find_similar_episodes"
)

// dropsTrigger reports whether the agent must never see t.
func (a Ablations) dropsTrigger(t signal.Trigger) bool {
	return a.NoNotes && t.Type == signal.ContextDue
}

// filterTools removes the tools an ablation takes away. It returns ts unchanged when none applies.
func (a Ablations) filterTools(ts []llm.Tool) []llm.Tool {
	if !a.NoNotes && !a.NoMemory {
		return ts
	}
	out := slices.DeleteFunc(slices.Clone(ts), func(t llm.Tool) bool {
		n := t.Def().Name
		return (a.NoNotes && n == toolOpsNotes) || (a.NoMemory && n == toolSimilarEps)
	})
	if a.NoMemory { // the model cannot cite episodes it cannot see
		for i, t := range out {
			if t.Def().Name == toolPropose {
				out[i] = withoutProperty{Tool: t, prop: "episodeRefs"}
			}
		}
	}
	return out
}

const toolPropose = "propose_scaling"

// withoutProperty is a tool whose advertised input schema lacks one top-level property.
type withoutProperty struct {
	llm.Tool
	prop string
}

func (w withoutProperty) Def() llm.ToolDef {
	d := w.Tool.Def()
	var sch map[string]any
	if json.Unmarshal(d.InputSchema, &sch) != nil {
		return d
	}
	if props, ok := sch["properties"].(map[string]any); ok {
		delete(props, w.prop)
	}
	if b, err := json.Marshal(sch); err == nil {
		d.InputSchema = b
	}
	return d
}
