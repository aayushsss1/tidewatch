# Concepts

Tidewatch has two layers. The **baseline** is a deterministic, forecast-driven autoscaler that always runs. The optional **agent** is an LLM that can only add temporary capacity on top of it.

```mermaid
flowchart LR
  P[(Prometheus<br/>load metric)] --> F[Forecast models<br/>Holt-Winters, seasonal naive<br/>+ track records]
  F --> B[Baseline replicas<br/>time-to-ready lookahead]
  B --> M{{"effective = max(baseline, override)"}}
  A[Agent layer<br/>triggers, tools, memory] -. "lift-only override<br/>max 2h" .-> M
  M --> G[Guardrails<br/>bounds, max step, cooldown,<br/>stabilization, total budget]
  G --> S[Scale subresource<br/>Deployment etc.]
  S -. pod startup times .-> B
  F --> A
```

## The baseline

Every tick (for each `TideWorkload`) the engine does the following.

1. **Read load.** It runs the policy's PromQL query (`load.profiles[*].query`) against Prometheus for the configured `forecasting.history` at `forecasting.step` resolution. Gaps are filled where short; if too many points are missing the forecast is marked unavailable (`insufficient_data`) and the workload can only scale up.
2. **Forecast.** Each model in `forecasting.models` (default `holt-winters` and `seasonal-naive`) produces a forecast with a prediction interval over `forecasting.horizon`, using `forecasting.seasonality` as the cycle length (for example 24h).
3. **Keep a track record.** Every forecast is scored against what later happened (sMAPE and interval coverage per model and lead time, over `forecasting.accuracyWindow`). The model with the best record is the *trusted* model; until a model has enough samples the engine falls back to seasonal naive.
4. **Compute baseline replicas.** Replicas = `ceil(load / (targetPerReplica x headroom))`, taken as the larger of two numbers: the forecast's upper bound at a point *time-to-ready* ahead, and the current load (a reactive floor). Time-to-ready is the observed p90 pod startup time plus a margin of two steps, so capacity is requested early enough to be ready when the load arrives. Until pod startups have been observed, `--default-time-to-ready` (60s) is used.
5. **Apply guardrails** (below) and write the result to the scale subresource, unless the policy is in `Shadow` mode.

When load data is degraded (gaps or a failed query) the baseline may only scale up, never down.

## Guardrails

Guardrails are the last step for every decision, whether it came from the baseline or the agent:

- `minReplicas` and `maxReplicas` bounds (workload annotations may only tighten them);
- `scaleUp.maxStep` and `scaleDown.maxStep`, the largest change per decision;
- `scaleUp.cooldown`, `scaleDown.cooldown` and `scaleDown.stabilizationWindow` (scale-down waits for the highest recent recommendation);
- `maxTotalReplicas`, a budget across all workloads of a policy;
- conflict detection: a workload that another policy or an HPA also manages is not touched;
- external changes: if someone else changed the replica count, Tidewatch backs off for a cooldown instead of fighting.

Each decision records a `verdict` (`applied`, `clamped`, `shadow`, `held`, `rejected`, ...) and the `reasons` it was limited.

## The agent layer

The agent is off by default (`spec.agent.enabled: false`, operator flag `--llm-provider=none`). When enabled it adds a loop on top of the baseline; it never replaces it.

**Triggers.** Deterministic code, with no LLM call, watches each workload and raises a trigger when something looks off:

| Trigger | Meaning |
| --- | --- |
| `ForecastBreach` | The forecast says capacity will be short. |
| `Anomaly` | Load is outside the trusted model's interval for several steps. |
| `ModelDisagreement` | The models' forecast peaks differ by more than 40% and straddle current capacity. |
| `WorkloadChange` | A rollout, 3 or more container restarts in 5 minutes, an OOM kill, or a replica change by another actor. |
| `ContextDue` | The ops notes announce an event with a time that is coming up (an RFC 3339 timestamp, or `HH:MM UTC` / `HH:MM <IANA zone>`). |
| `OverProvisioned` | Every model forecasts under half of current capacity for the whole horizon. |

**Incidents.** Triggers within a policy are grouped into one incident (for example `frontend`, `api` and `worker` moving together), and a burst of triggers is collapsed into a single investigation ("storm mode").

**Investigation.** The agent calls read-only tools to gather evidence: forecasts and their accuracy, workload state, events, rollout history, past decisions, related workloads, PromQL queries (scoped to the incident's namespaces), ops notes and similar past episodes. It ends by calling exactly one terminal tool: `propose_scaling` or `no_action`. See [The agent](agent.md) for the full list and what data leaves the cluster.

**Overrides.** A proposal is a `minReplicas` *floor* for named workloads with a start and an end (default 30 minutes, **at most 2 hours**). The engine computes

```
effective = max(baseline, override)
```

and then applies the same guardrails as any other decision. An override can therefore only raise replicas; it can never lower the baseline's number. The engine also releases an override early once the event has clearly happened and load has stayed within baseline capacity for 10 minutes.

**Approval.** In `Manual` mode (default) a proposal waits in `status.pendingApprovals` until a human approves or rejects it (`kubectl tidewatch approve|reject`), and expires after `approvalTimeout` (default 10 minutes). In `Auto` mode a proposal at or above `minConfidence` (default 0.6) is applied immediately.

**Episodes and memory.** When an incident ends the operator records a `TideEpisode`: the lead workload, the members that lagged it, a 32-point normalized load shape, the peak ratio, the calendar slot, the action taken and a scored outcome (was it timely, was it needed, how many replica-minutes were wasted). The agent can retrieve similar episodes with `find_similar_episodes`, and you can add your own by hand (`source: manual`).

## Safety guarantees

In plain words:

- **The agent can only add capacity.** There is no tool that scales down, deletes, or edits anything. Its only write is a proposed replica floor.
- **Every override expires.** It has an end time, never more than two hours out. When the agent is wrong the cost is limited to extra replicas for that window.
- **Guardrails apply to everything.** An override cannot exceed `maxReplicas`, `maxTotalReplicas` or the max step per decision.
- **The baseline never waits for the agent.** If the agent is disabled, slow, over budget or the provider is down, scaling continues exactly as without it. Provider failures open a circuit breaker; the token budget (`--agent-token-budget-per-hour`, default 200000) caps spend.
- **Humans stay in the loop if you want them.** In `Manual` mode nothing changes until someone approves.
- **Shadow mode first.** A policy in `Shadow` mode records what it would do and changes nothing.

**Worst-case cost bound.** The most a wrong or manipulated agent can cost is bounded by the policy: no workload can exceed its `maxReplicas`, the policy as a whole cannot exceed `maxTotalReplicas`, each override lasts at most 2 hours, and the agent can only act as often as its token budget and the approval mode allow. In `Manual` mode that cost is zero until a human approves. The cost of a wrong agent is extra replicas for a bounded time, never an outage caused by scaling down.

## Multi-tenancy and security

Anyone who can create a `TidePolicy` can make the operator act with its own permissions, so three controls limit what a policy can reach.

**Namespace rule.** A policy selects workloads only in its own namespace. Namespaces written in `selector.namespaces` that are not the policy's own are ignored and listed in the policy's `NamespaceScope` condition (reason `CrossNamespaceSelectionDisabled`, with a Warning event once per change). A `namespaceSelector` is applied to the policy's own namespace only: the operator does not list other namespaces, and the condition says so without naming any. `TideWorkload` objects already created in other namespaces are deleted, so scaling there stops, and a `TideWorkload` that claims a policy from another namespace is ignored. To let policies span namespaces, run the operator with `--allow-cross-namespace-policies` (chart: `operator.allowCrossNamespacePolicies=true`) and restrict who may create `TidePolicy` objects with RBAC.

**Prometheus URL allowlist.** By default a policy's `spec.prometheus.url` can be anything the operator can reach, including internal services and cloud metadata endpoints. Set `--allowed-prometheus-urls` (chart: `operator.allowedPrometheusURLs`) to a comma-separated list of URLs. A policy URL is accepted only if its scheme and host:port match an entry exactly (host case-insensitive) and its path equals the entry's path or lies below it on a path-segment boundary; URLs with credentials are refused. `http://prom` does not allow `http://prom.evil.com`, and `/prom` does not allow `/prometheus`. Every request is checked, including each redirect hop, so an allowed host cannot bounce the operator elsewhere. A refused URL makes no request and shows reason `PrometheusURLNotAllowed`. Prometheus failures are reported in status only as "Prometheus query failed; see operator logs".

**Bounded Prometheus calls.** `spec.prometheus.timeout` is capped at 30s, and a response larger than 16 MiB is rejected, so one policy cannot hold the engine's workers or exhaust its memory. One slow policy delays only itself: each policy's Prometheus reads run under a 30s deadline, a tick waits at most 2s for the policies it started, and a policy still running is skipped by later ticks until it finishes (`tidewatch_phase1_skipped_total` counts the skipped workloads). `--workers` is shared by all policies, each getting an equal share and at least one.

See also [approver identity](agent.md#approving) for who may approve agent overrides, and [metrics TLS](observability.md#scrape-tls) for protecting the metrics endpoint.

Also add a Kubernetes `NetworkPolicy` that limits the operator pod's egress to the Prometheus servers, the Kubernetes API and, if the agent is on, the LLM provider and Slack. The allowlist is checked inside the operator; a `NetworkPolicy` enforces the same limit from the network.
