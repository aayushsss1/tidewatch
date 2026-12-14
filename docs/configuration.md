# Configuration reference

Three custom resources in API group `tidewatch.dev/v1alpha1`:

- **TidePolicy** (you write it): which workloads to manage, how to measure load, guardrails, agent settings.
- **TideWorkload** (the operator writes it): one per selected target, holding the forecast, decisions and overrides.
- **TideEpisode**: a recorded or hand-written past incident, used as agent memory.

Durations use Go syntax (`30s`, `10m`, `168h`). Quantities that are decimals (`headroom`, `targetPerReplica`, `minConfidence`, `peakRatio`) are strings such as `"0.8"`. The CRD schemas in `config/crd/bases` are the source of truth; this page is derived from `api/v1alpha1`.

## TidePolicy

`kubectl get tidepolicy` shows mode, selected workloads and age.

### spec

| Field | Type | Default | Meaning |
| --- | --- | --- | --- |
| `mode` | `Shadow` or `Active` | `Shadow` | `Shadow` records decisions without changing replicas; `Active` enforces them on the scale subresource. |
| `prometheus.url` | string, required | | Prometheus base URL for load history. |
| `prometheus.timeout` | duration | `5s` | Query timeout. |
| `selector.namespaces` | list of strings | policy's namespace | Namespaces to select from. Unioned with `namespaceSelector`; when both are empty the policy's own namespace is used. Namespaces other than the policy's own are ignored unless the operator runs with `--allow-cross-namespace-policies`. |
| `selector.namespaceSelector` | label selector | none | Selects namespaces by label. The same rule applies: only the policy's own namespace counts unless cross-namespace policies are allowed. |
| `selector.matchLabels`, `selector.matchExpressions` | label selector | everything | Selects the workloads by their labels. |
| `selector.kinds` | list of `{apiVersion, kind}`, at least 1, required | | Kinds to manage, for example `apps/v1 Deployment`. A kind must have a scale subresource; others are skipped and reported in the policy's conditions. |
| `load.defaultProfile` | string, required | | Name of the profile in `load.profiles` used unless a workload overrides it. |
| `load.profiles` | map name to profile, at least 1, required | | Named load definitions (below). |
| `load.headroom` | decimal string in (0, 1] | `"0.8"` | Fraction of `targetPerReplica` a replica is planned to carry. |
| `forecasting.horizon` | duration | `30m` | How far ahead to forecast. |
| `forecasting.history` | duration | `168h` | How much Prometheus history to read. |
| `forecasting.step` | duration | `1m` | Query resolution. `history / step` must be at most 11000 points. |
| `forecasting.seasonality` | duration | `24h` | Cycle length for the seasonal models. |
| `forecasting.accuracyWindow` | duration | `24h` | Window over which each model's accuracy is scored. |
| `forecasting.models` | list of strings | `[holt-winters, seasonal-naive]` | Models to run. |
| `guardrails.minReplicas` | int, at least 0 | `1` | Lower bound. |
| `guardrails.maxReplicas` | int, at least 1, required | | Upper bound, also for agent overrides. |
| `guardrails.maxTotalReplicas` | int, at least 1 | none | Budget across all workloads of the policy; limits scale-ups. |
| `guardrails.scaleUp.maxStep` | int, at least 1 | `5` | Max replicas added per decision. |
| `guardrails.scaleUp.cooldown` | duration | `60s` | Minimum time between scale-ups. |
| `guardrails.scaleDown.maxStep` | int, at least 1 | `2` | Max replicas removed per decision. |
| `guardrails.scaleDown.cooldown` | duration | `300s` | Minimum time between scale-downs. |
| `guardrails.scaleDown.stabilizationWindow` | duration | `10m` | Scale-down goes to the highest recommendation within this window. |
| `agent.*` | | | See below. |

A `load.profiles.<name>` entry has:

| Field | Type | Meaning |
| --- | --- | --- |
| `query` | string, required | PromQL returning one series of load for the workload. The Go template variables `{{ .Namespace }}`, `{{ .Name }}` and `{{ .Kind }}` are filled in per target. |
| `targetPerReplica` | decimal string, required | Load one replica can serve, in the query's units. |

### spec.agent

| Field | Type | Default | Meaning |
| --- | --- | --- | --- |
| `enabled` | bool | `false` | Turn the agent on for this policy. It also needs an operator `--llm-provider` and key. |
| `approval` | `Manual` or `Auto` | `Manual` | `Manual`: a human approves each proposal. `Auto`: proposals at or above `minConfidence` apply immediately. |
| `approvalTimeout` | duration | `10m` | Manual mode: a pending proposal expires after this. |
| `minConfidence` | decimal string | `"0.6"` | Proposals below this confidence are discarded. |
| `maxToolCalls` | int, 1 to 20 | `8` | Tool calls per investigation. |
| `investigationTimeout` | duration | `60s` | Wall-time limit per investigation. |
| `context.notes` | string, max 2048 chars | empty | Ops notes the agent can read (`get_ops_notes`). |
| `context.configMapRef.name` | string | none | A ConfigMap in the policy's namespace whose values are appended to the notes (total capped at 2048 bytes). |
| `redactEventMessages` | bool | `false` | Remove Kubernetes event messages from what the agent sees. |
| `notifyOnAuto` | bool | `false` | Post a Slack message when an override is auto-applied. |

### status

`observedGeneration`, `selectedWorkloads` and `conditions`.

### Workload annotations

Set on the target (for example the Deployment). Annotations may only tighten the policy, never loosen it; a value outside the allowed range is ignored and reported as a warning.

| Annotation | Effect |
| --- | --- |
| `tidewatch.dev/paused: "true"` | Hold the workload: decisions are recorded, nothing is applied. |
| `tidewatch.dev/min-replicas` | Raise the minimum (between the policy's `minReplicas` and the effective maximum). |
| `tidewatch.dev/max-replicas` | Lower the maximum (between the policy's `minReplicas` and its `maxReplicas`). |
| `tidewatch.dev/target-per-replica` | Override `targetPerReplica` (decimal greater than 0). |
| `tidewatch.dev/load-profile` | Use another profile from `load.profiles`. |

## TideWorkload

Created and owned by the operator in each target's namespace; do not edit it. It is deleted when its policy stops selecting the target or the policy is deleted. `kubectl get tideworkloads` shows kind, replicas, desired, forecast peak, trusted model, last action and mode (`-o wide` adds active overrides). The annotations `tidewatch.dev/approve` and `tidewatch.dev/reject` (value `<incident-id>@<user>`) are how approvals reach the engine; `kubectl tidewatch approve` sets them for you.

### spec

| Field | Meaning |
| --- | --- |
| `policyRef.namespace`, `policyRef.name` | The governing TidePolicy. |
| `targetRef.apiVersion`, `.kind`, `.name` | The scaled object. |

### status

| Field | Meaning |
| --- | --- |
| `currentReplicas`, `readyReplicas`, `desiredReplicas` | Observed and wanted counts. |
| `baselineReplicas` | What the baseline wanted before any override. |
| `mode` | Mode of the governing policy. |
| `load` | Latest observed load. |
| `trustedModel`, `forecastPeak`, `peakTime` | The trusted model and its peak over the horizon. |
| `forecasts[]` | Per model: `model`, `peak`, `peakTime`, `lower`, `upper`. |
| `accuracy[]` | Per model and lead time: `smape`, `coverage`, `samples`. |
| `timeToReady` | Observed pod startup `p50Seconds`, `p90Seconds`, `samples`. |
| `decisions[]` | Newest first, at most 5. Each has `time`, `source` (`baseline` or `agent`), `desired`, `final`, `verdict`, `reasons`, and for the agent `incidentId`, `provider`, `model`, `promptVersion`, tool `trace` (at most 8), and a scored `outcome`. |
| `lastInvestigation` | The newest agent decision, kept after it rotates out of `decisions`. |
| `overrides[]` | Active or scheduled overrides (at most 3): `id`, `incidentId`, `minReplicas`, `start`, `end`, `reason`, `approvedBy`. |
| `pendingApprovals[]` | Manual-mode proposals (at most 3): `incidentId`, `override`, `confidence`, `reason`, `expires`, `trace`. |
| `recentOutcomes[]` | Last 10 scored proposals. |
| `lastAction`, `lastScaleUpTime`, `lastScaleDownTime` | Human-readable summary and timestamps. |
| `conditions[]` | `Forecasting`, `Conflict`, `Paused`, `BudgetLimited`, `AnnotationsIgnored`, `Ready`, `AgentAvailable`. |

Verdicts: `applied`, `clamped` (applied but limited by a guardrail), `shadow`, `held` (nothing to change or blocked by a cooldown or pause), `rejected` (conflict, or a human rejected it), `pending`, `expired`, `superseded`. Guardrail reasons include `bounds`, `max_step`, `cooldown`, `stabilization`, `budget`, `external_change`, `conflict`, `paused` and `metrics_unavailable`.

## TideEpisode

A past incident. The operator records these when agent incidents end (`source: recorded`, labelled `tidewatch.dev/lead`, at most 50 per lead workload, oldest removed first); you can add your own (`source: manual`, never deleted). `kubectl get tideepisode` shows lead, peak ratio, start, source and age.

| Field | Type | Meaning |
| --- | --- | --- |
| `policyRef.namespace`, `.name` | strings, required | The policy the episode belongs to. |
| `lead` | string, required | Workload whose load rose first. |
| `members[]` | `{workload, lagSeconds}` | Workloads that moved with the lead, and how far they lagged. |
| `start`, `peakAt`, `end` | time, required | Episode window and peak. |
| `shape` | list of 32 decimal strings, or empty | z-normalized load shape of the lead (may be negative). Used for similarity search. |
| `peakRatio` | decimal string, required | Peak load relative to the pre-episode level. |
| `calendar` | `{weekday, hour 0-23, timezone}` | Where it falls in the weekly cycle. |
| `context` | `{opsNote (max 200 chars), deploy bool}` | Human context. |
| `action` | string | What was done. |
| `outcome` | `{timely, needed, wastedReplicaMinutes, scoredAt}` | Retrospective score. |
| `source` | `recorded` or `manual`, required | Origin. |
| `notes` | string | Free text the agent can read. |
| `historyCoverageHours` | int | Hours of history available when recorded. |

## Operator flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `--llm-provider` | `none` | `none`, `anthropic` or `openai` (any OpenAI-compatible server with tool calling). |
| `--llm-model` | `claude-sonnet-5-5` | Model for the agent. |
| `--llm-base-url` | empty | Base URL for `--llm-provider=openai` (empty means `https://api.openai.com/v1`). |
| `--agent-workers` | `4` | Parallel agent investigations. |
| `--agent-token-budget-per-hour` | `200000` | LLM tokens the agent may spend per clock hour. |
| `--slack-webhook-secret` | empty | Name of a Secret in the operator namespace whose `webhookUrl` key holds a Slack incoming-webhook URL. |
| `--allow-cross-namespace-policies` | `false` | Let a TidePolicy select workloads outside its own namespace (`selector.namespaces`, `namespaceSelector`). When off, other namespaces are ignored and reported in the policy's `NamespaceScope` condition. |
| `--allowed-prometheus-urls` | empty | Comma-separated Prometheus URLs policies may use. Empty accepts any URL. See [Multi-tenancy and security](concepts.md#multi-tenancy-and-security). |
| `--workers` | `8` | Parallel workers evaluating workloads, divided among the policies evaluated in a tick: each gets `max(1, workers / policies)`, so a stuck policy cannot hold the others up. Total concurrency is therefore at most `max(workers, policies)` (passes still running from earlier ticks can add to it briefly). |
| `--dry-run` | `false` | Never write the scale subresource, whatever the policy mode. |
| `--default-time-to-ready` | `60s` | Pod startup time assumed until enough startups have been observed. |
| `--metrics-bind-address` | `0` (off) | Metrics address, for example `:8443`. |
| `--metrics-secure` | `true` | Serve metrics over HTTPS with authentication. |
| `--health-probe-bind-address` | `:8081` | Probe endpoint. |
| `--leader-elect` | `false` | Leader election; needed for more than one replica. |
| `--webhook-port`, `--webhook-cert-path`, `--webhook-cert-name`, `--webhook-cert-key` | `9443`, empty, `tls.crt`, `tls.key` | Webhook server (port `-1` disables it). |
| `--metrics-cert-path`, `--metrics-cert-name`, `--metrics-cert-key` | empty, `tls.crt`, `tls.key` | Metrics server certificate. |
| `--enable-http2` | `false` | Enable HTTP/2 on the metrics and webhook servers. |

The API key is read from the environment variable `TIDEWATCH_LLM_API_KEY`. The standard controller-runtime zap logging flags are also accepted.

## Helm values

The chart exposes these flags and more (resources, scheduling, ServiceMonitor, Grafana dashboard, alerts, RBAC). See the [chart README](https://github.com/aayushsss1/tidewatch/blob/main/charts/tidewatch/README.md) for the full values table, for example `agent.provider` for `--llm-provider`, `llm.existingSecret` for the key Secret and `operator.slackWebhookSecret`.
