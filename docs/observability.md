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

## Dashboard

The dashboard (uid `tidewatch`) has a `datasource` variable and multi-select `namespace` and `workload` variables (both include All).

| Row | Panel | Metrics |
| --- | --- | --- |
| Overview | Workloads managed | `tidewatch_desired_replicas` |
| Overview | Active overrides | `tidewatch_overrides_active` |
| Overview | Investigations (24h), Tokens (1h), Token budget remaining | `tidewatch_agent_investigations_total`, `tidewatch_agent_tokens_total`, `tidewatch_agent_budget_remaining` |
| Overview | Engine errors (1h) | `controller_runtime_reconcile_errors_total` |
| Per workload | Forecast with bands | `tidewatch_forecast{bound="point\|lower\|upper"}` |
| Per workload | Capacity ratio (1.0 line) | `tidewatch_capacity_ratio` |
| Per workload | Ready vs desired vs baseline-only replicas | `kube_deployment_status_replicas_ready` (kube-state-metrics), `tidewatch_desired_replicas`, `tidewatch_baseline_only_replicas` |
| Per workload | Override lift | `tidewatch_desired_replicas - tidewatch_baseline_only_replicas`; non-zero spans are override windows |
| Per workload | Decisions by source and verdict, Active overrides | `tidewatch_decisions_total`, `tidewatch_overrides_active` |
| Forecast quality | sMAPE by model and lead; override outcomes | `tidewatch_forecast_error`, `tidewatch_decision_outcome_total` |
| Agent | Investigations by trigger and result, tool calls | `tidewatch_agent_investigations_total`, `tidewatch_agent_tool_calls_total` |
| Agent | Tokens by direction, latency p50/p95 | `tidewatch_agent_tokens_total`, `tidewatch_agent_latency_seconds` |
| Agent | Budget skips, circuit breaker, queue, dropped triggers, storm | `tidewatch_agent_investigations_total{result="skipped_budget_exhausted"}`, `tidewatch_agent_circuit_open`, `tidewatch_agent_queue_depth`, `tidewatch_agent_triggers_dropped_total`, `tidewatch_agent_storm` |
| Operator health | Reconciles and errors, workqueue depth and wait, step duration | `controller_runtime_reconcile_total`, `controller_runtime_reconcile_errors_total`, `workqueue_depth`, `workqueue_queue_duration_seconds`, `tidewatch_step_duration_seconds` |

Limits: the operator does not export the observed load, so the forecast panel shows the forecast and its bands only (the capacity ratio is load against capacity). It does not export pending approvals or per-override windows either. The ready-replicas series is joined by the `<deployment>-deploy` workload naming, so it covers Deployment targets only.

## Metrics

| Name | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `tidewatch_forecast` | gauge | `model`, `bound` (point, lower, upper), `namespace`, `workload` | Forecast load at the horizon point. |
| `tidewatch_forecast_error` | gauge | `model`, `lead`, `namespace`, `workload` | Windowed sMAPE of a model at a lead time. |
| `tidewatch_capacity_ratio` | gauge | `namespace`, `workload` | Load / (ready replicas x target per replica). Above 1 the workload is short. |
| `tidewatch_desired_replicas` | gauge | `namespace`, `workload` | Replicas wanted before guardrails (baseline plus any override). |
| `tidewatch_baseline_only_replicas` | gauge | `namespace`, `workload` | Replicas the baseline wanted before any override. |
| `tidewatch_decisions_total` | counter | `source` (baseline, agent), `verdict` (applied, clamped, shadow, held, rejected, ...), `namespace`, `workload` | One increment per engine decision. |
| `tidewatch_decision_outcome_total` | counter | `outcome` (timely, late, unneeded) | Scored agent overrides. |
| `tidewatch_step_duration_seconds` | histogram | `namespace`, `workload` | Time to evaluate one workload in a tick. |
| `tidewatch_overrides_active` | gauge | none | Overrides whose window covers now. |
| `tidewatch_agent_investigations_total` | counter | `trigger`, `result` | Investigations; skips appear as `result="skipped_*"` (for example `skipped_budget_exhausted`). |
| `tidewatch_agent_tool_calls_total` | counter | `tool` | Agent tool calls. |
| `tidewatch_agent_tokens_total` | counter | `provider`, `direction` (input, output) | LLM tokens used. |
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
Warning. More than half of a workload's decisions were held or rejected for 15m.
Runbook: inspect the reasons on the TideWorkload status; typical causes are failing writes to the scale subresource (RBAC, HPA conflict) or a cooldown or step guardrail that blocks every step.

### TidewatchAgentBudgetExhausted
Warning. Investigations were skipped because the hourly token budget ran out.
Runbook: raise `agent.tokenBudgetPerHour`, reduce noisy triggers, or accept baseline-only operation until the hour rolls over.

### TidewatchAgentCircuitOpen
Warning. The LLM provider circuit breaker has been open for 10m, so the agent cannot investigate; baseline forecasting continues.
Runbook: check provider status and the API key Secret, the `--llm-base-url`, and network egress; the breaker closes after a successful probe.
