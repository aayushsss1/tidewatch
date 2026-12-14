# Observability

Tidewatch exposes Prometheus metrics on the manager's metrics endpoint. The Helm chart ships a Grafana dashboard and a PrometheusRule with alerts.

## Enable the dashboard and alerts

```sh
helm upgrade --install tidewatch ./charts/tidewatch -n tidewatch-system \
  --set serviceMonitor.enabled=true \
  --set grafanaDashboard.enabled=true \
  --set prometheusRule.enabled=true --set prometheusRule.labels.release=kps
```

- `grafanaDashboard.*` renders a ConfigMap labelled `grafana_dashboard: "1"` (the kube-prometheus-stack Grafana sidecar default). Set `grafanaDashboard.namespace` if Grafana watches another namespace, and `grafanaDashboard.annotations.grafana_folder` to choose a folder.
- `prometheusRule.labels` must match your Prometheus `ruleSelector` (kube-prometheus-stack selects its own release label, for example `release: kps`).
- The alerts that use `job=` assume the operator target's `job` label is the metrics Service name; override with `prometheusRule.jobName`.
- `make demo` loads the same dashboard JSON into the demo Grafana (`kubectl -n monitoring port-forward svc/kps-grafana 3000:80`, then open http://localhost:3000/d/tidewatch).

## Scrape TLS

The operator serves metrics over HTTPS with a self-signed certificate and requires a bearer token. Out of the box the ServiceMonitor uses `insecureSkipVerify: true`, so scraping works immediately but Prometheus sends its token without verifying the server certificate. To verify it, set `metrics.certManager.enabled=true` (cert-manager issues the certificate and the ServiceMonitor trusts its CA) or provide a CA with `serviceMonitor.tlsCA.secretName` / `serviceMonitor.tlsCA.configMapName`. See the [chart README](https://github.com/aayushsss1/tidewatch/blob/main/charts/tidewatch/README.md#tls-verification-trade-off).

## Dashboard

The dashboard (uid `tidewatch`) has a `datasource` variable and multi-select `namespace` and `workload` variables (both include All).

| Row | Panel | Metrics |
| --- | --- | --- |
| Overview | Workloads managed | `tidewatch_desired_replicas` |
| Overview | Pending approvals | `tidewatch_agent_pending_approvals` |
| Overview | Active overrides | `tidewatch_overrides_active` |
| Overview | Investigations (24h), Tokens (1h), Token budget remaining | `tidewatch_agent_investigations_total`, `tidewatch_agent_tokens_total`, `tidewatch_agent_budget_remaining` |
| Overview | Engine errors (1h) | `controller_runtime_reconcile_errors_total` |
| Per workload | Observed load vs forecast with bands | `tidewatch_observed_load`, `tidewatch_forecast{bound="point\|lower\|upper"}` |
| Per workload | Capacity ratio (1.0 line) | `tidewatch_capacity_ratio` |
| Per workload | Ready vs desired vs baseline-only replicas | `kube_deployment_status_replicas_ready` (kube-state-metrics), `tidewatch_desired_replicas`, `tidewatch_baseline_only_replicas` |
| Per workload | Override windows (state timeline), override floor | `tidewatch_override_active`, `tidewatch_override_replicas`, `tidewatch_baseline_only_replicas` |
| Per workload | Decisions by source and verdict | `tidewatch_decisions_total` |
| Forecast quality | sMAPE by model and lead; override outcomes | `tidewatch_forecast_error`, `tidewatch_decision_outcome_total` |
| Agent | Investigations by trigger and result, tool calls | `tidewatch_agent_investigations_total`, `tidewatch_agent_tool_calls_total` |
| Agent | Tokens by direction, latency p50/p95 | `tidewatch_agent_tokens_total`, `tidewatch_agent_latency_seconds` |
| Agent | LLM requests by outcome, LLM latency p50/p95 | `tidewatch_llm_requests_total`, `tidewatch_llm_request_duration_seconds` |
| Agent | Budget skips, circuit breaker, queue, dropped triggers, storm | `tidewatch_agent_investigations_total{result="skipped_budget_exhausted"}`, `tidewatch_agent_circuit_open`, `tidewatch_agent_queue_depth`, `tidewatch_agent_triggers_dropped_total`, `tidewatch_agent_storm` |
| Operator health | Reconciles and errors, workqueue depth and wait, step duration | `controller_runtime_reconcile_total`, `controller_runtime_reconcile_errors_total`, `workqueue_depth`, `workqueue_queue_duration_seconds`, `tidewatch_step_duration_seconds` |

Limits: the ready-replicas series is joined by the `<deployment>-deploy` workload naming, so it covers Deployment targets only.

## Metrics

| Name | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `tidewatch_forecast` | gauge | `model`, `bound` (point, lower, upper), `namespace`, `workload` | Forecast load at the horizon point. |
| `tidewatch_forecast_error` | gauge | `model`, `lead`, `namespace`, `workload` | Windowed sMAPE of a model at a lead time. |
| `tidewatch_capacity_ratio` | gauge | `namespace`, `workload` | Load / (ready replicas x target per replica). Above 1 the workload is short. |
| `tidewatch_desired_replicas` | gauge | `namespace`, `workload` | Replicas wanted before guardrails (baseline plus any override). |
| `tidewatch_baseline_only_replicas` | gauge | `namespace`, `workload` | Replicas the baseline wanted before any override. |
| `tidewatch_decisions_total` | counter | `source` (baseline, agent), `verdict` (applied, clamped, shadow, held, rejected, ...), `namespace`, `workload` | One increment per engine decision. |
| `tidewatch_blocked_decisions_total` | counter | `namespace`, `workload` | Decisions held or rejected while the desired replica count differed from the current one (a guardrail, an HPA conflict or a failed write blocked a needed change). Pauses and steady-state holds are not counted. |
| `tidewatch_decision_outcome_total` | counter | `outcome` (timely, late, unneeded) | Scored agent overrides. |
| `tidewatch_step_duration_seconds` | histogram | `namespace`, `workload` | Time to evaluate one workload in a tick. |
| `tidewatch_observed_load` | gauge | `namespace`, `workload` | Load the engine read from Prometheus at its last evaluation, same units as `tidewatch_forecast`. The series is removed while there is no reading (query failed or no data). |
| `tidewatch_override_active` | gauge | `namespace`, `workload` | 1 while an agent override covers now. Overrides come only from the agent (an approved proposal is still an agent override), so there is no `source` label. |
| `tidewatch_override_replicas` | gauge | `namespace`, `workload` | Replica floor of the active override, 0 when none. |
| `tidewatch_override_expiry_timestamp_seconds` | gauge | `namespace`, `workload` | Unix time the active override ends, 0 when none. |
| `tidewatch_agent_pending_approvals` | gauge | `namespace`, `workload` | Manual-mode proposals awaiting approval (`sum by (namespace)` for a namespace total). |
| `tidewatch_overrides_active` | gauge | none | Overrides whose window covers now, cluster-wide. |
| `tidewatch_llm_requests_total` | counter | `provider`, `model`, `outcome` (ok, error) | LLM provider requests, recorded for every provider. |
| `tidewatch_llm_request_duration_seconds` | histogram | `provider`, `model` | Wall time of one LLM provider request. |
| `tidewatch_agent_investigations_total` | counter | `trigger`, `result` | Investigations; skips appear as `result="skipped_*"` (for example `skipped_budget_exhausted`). |
| `tidewatch_agent_tool_calls_total` | counter | `tool` | Agent tool calls. |
| `tidewatch_agent_tokens_total` | counter | `provider`, `direction` (input, output, cache_read, cache_write) | LLM tokens used. `input` excludes cached tokens, which are counted as `cache_read` and `cache_write`. |
| `tidewatch_agent_latency_seconds` | histogram | none | Wall time of one investigation. |
| `tidewatch_agent_queue_depth` | gauge | none | Incidents waiting for investigation. |
| `tidewatch_agent_budget_remaining` | gauge | none | Tokens left in this hour's budget (updated when an investigation runs). |
| `tidewatch_agent_circuit_open` | gauge | `provider` | 1 while the provider circuit breaker is not closed. |
| `tidewatch_agent_storm` | gauge | none | 1 while a trigger storm is active. |
| `tidewatch_agent_triggers_dropped_total` | counter | none | Triggers dropped because the runner's buffer was full. |

The operator also serves the standard controller-runtime metrics (`controller_runtime_reconcile_*`, `workqueue_*`).

## Alerts and runbooks

Thresholds are set under `prometheusRule.thresholds` in the chart values.

### TidewatchOperatorDown
Critical. No healthy scrape of the operator for 5m. While it is down nothing is forecast and replica counts stay where they were.
Runbook: `kubectl -n tidewatch-system get pods` and `logs`; check the Deployment events, image pull and OOM kills; check the ServiceMonitor selects the metrics Service and that `prometheusRule.jobName` matches the target's `job` label.

### TidewatchCapacityShortfall
Warning. `tidewatch_capacity_ratio` above 1 for 5m: load exceeds ready replicas times target per replica.
Runbook: compare the dashboard's ready, desired and baseline-only replicas. If desired is above ready, pods are starting (check time-to-ready, image pulls, node capacity). If desired equals ready, the guardrails (`maxReplicas`, `maxStep`, cooldowns) or `targetPerReplica` are limiting; check `kubectl get tideworkload -o yaml` for the decision reasons.

### TidewatchReconcileErrors
Warning. A controller returned reconcile errors continuously for 15m.
Runbook: read the operator logs for the failing controller; common causes are missing RBAC, an unreachable Prometheus URL in the TidePolicy, or an invalid selector.

### TidewatchEngineStalled
Critical. Workloads are managed but no decision was recorded for 10m.
Runbook: with several replicas only the leader decides, so check leader election (`kubectl -n tidewatch-system get lease`) and the operator logs; look at `tidewatch_step_duration_seconds` and the workqueue panels for a blocked engine.

### TidewatchEngineHeld
Warning. More than half of a workload's decisions for 15m needed a replica change that was held or rejected (`tidewatch_blocked_decisions_total` over `tidewatch_decisions_total`). A workload that is already right-sized holds every tick and does not count.
Runbook: inspect the reasons on the TideWorkload status; typical causes are failing writes to the scale subresource (RBAC, HPA conflict) or a cooldown or step guardrail that blocks every step.

### TidewatchAgentBudgetExhausted
Warning. Investigations were skipped because the hourly token budget ran out.
Runbook: raise `agent.tokenBudgetPerHour`, reduce noisy triggers, or accept baseline-only operation until the hour rolls over.

### TidewatchLLMErrors
Warning. More than half of LLM requests to a provider failed for 15m (`prometheusRule.thresholds.llmErrorRatio`, `llmErrorsFor`).
Runbook: check the provider status page, the API key Secret and quota, `--llm-base-url` and egress; look at operator logs for the provider error. Baseline forecasting is unaffected.

### TidewatchAgentCircuitOpen
Warning. The LLM provider circuit breaker has been open for 10m, so the agent cannot investigate; baseline forecasting continues.
Runbook: check provider status and the API key Secret, the `--llm-base-url`, and network egress; the breaker closes after a successful probe.
