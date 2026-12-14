# Troubleshooting

Start with the TideWorkload. Its `conditions`, `decisions[].reasons` and `lastAction` usually name the cause:

```sh
kubectl get tideworkload <name> -n <ns> -o yaml
kubectl get tidepolicy <name> -n <policy-ns> -o yaml     # status.conditions, selectedWorkloads
kubectl -n tidewatch-system logs deploy/tidewatch   # operator logs (the Deployment is named after the release; with the documented `helm install tidewatch`, it is `tidewatch`)
kubectl get events -n <ns> --field-selector involvedObject.kind=TideWorkload
```

## No TideWorkloads are created

- Check `kubectl get tidepolicy` for `Workloads` of 0 and read the policy's `Ready` condition message; selection problems are listed there (for example `invalid selector`, `invalid namespaceSelector`, `kind apps/v1/X skipped: no scale subresource`).
- A policy that names other namespaces selects nothing there unless the operator runs with `--allow-cross-namespace-policies`; its `NamespaceScope` condition (reason `CrossNamespaceSelectionDisabled`) and a Warning event list the ignored namespaces.
- A `Forecasting` condition or policy `Ready` condition with reason `PrometheusURLNotAllowed` means the URL is not in `--allowed-prometheus-urls`. Status shows only "Prometheus query failed; see operator logs" for other Prometheus failures; the detail is in the operator log.
- If `selector.namespaces` and `namespaceSelector` are both empty, only the policy's own namespace is searched.
- `selector.matchLabels` applies to the workloads, not the namespaces. A workload without the labels is not selected.
- The operator needs RBAC to list and scale the kinds you select; the default RBAC covers Deployments and StatefulSets (`get`, `list`, `watch` and `deployments/scale`, `statefulsets/scale`). Other kinds need extra rules.

## Decisions say `held` or `rejected`

| Reason | What it means | What to do |
| --- | --- | --- |
| `conflict` (condition `Conflict`) | Another TidePolicy selects the same workload (`multiple_policies:<a>,<b>`), or an HPA targets it (`hpa:<name>`), or HPAs could not be listed (`hpa_unknown`, fail closed). Tidewatch refuses to scale it. | Remove the overlap, or delete the HPA. |
| `paused` | The `tidewatch.dev/paused: "true"` annotation is set. | Remove the annotation. |
| `external_change` | Someone else changed the replica count since Tidewatch last wrote it. | Expected after a manual `kubectl scale`; Tidewatch backs off for a cooldown. |
| `max_step`, `cooldown`, `stabilization`, `bounds`, `budget` | A guardrail limited the move (`clamped` or `held`). | Adjust the policy's `guardrails` if too tight. `budget` means `maxTotalReplicas` was reached (`BudgetLimited` condition). |
| `metrics_unavailable` | Prometheus is unreachable, not ready, or the query failed. The replica count is left as is. | Check `prometheus.url`, network policy, and run the query in Prometheus. |
| `no_data` | The query returned no data for the workload. | Check the query and its labels (the template variables are `{{ .Namespace }}`, `{{ .Name }}`, `{{ .Kind }}`). |
| `invalid_config` | A model name is not valid, or a profile, headroom or annotation value is invalid. | Read the condition message. |

In `Shadow` mode (the default) the verdict is `shadow` and nothing is applied. Switch to `mode: Active` to enforce. The operator flag `--dry-run` (`operator.dryRun` in Helm) also stops all writes.

## The forecast is missing or poor

- Condition `Forecasting` false with `insufficient_data`: too many gaps in the load series. The workload can still scale up reactively but will not scale down. Check that the metric exists for the whole `forecasting.history` window and that `forecasting.step` is not smaller than the scrape interval.
- `insufficient_history`: no model could fit. A seasonal model needs at least one full `forecasting.seasonality` period of history; lower `seasonality` or wait.
- Look at `status.accuracy`: high `smape` means the model does not fit your load. The engine trusts the model with the best track record and falls back to seasonal naive until enough samples exist.
- `history / step` above 11000 points is rejected by the CRD.

## It scales too late, too early, or too much

- Late: `status.timeToReady` shows the observed p90 startup. Until startups are observed the engine assumes `--default-time-to-ready` (60s); raise it for slow-starting pods. Also check `scaleUp.maxStep` and `scaleUp.cooldown`.
- Too much: `load.headroom` or `targetPerReplica` may be too conservative; compare `status.load` with your pods' real capacity.
- Not scaling down: `scaleDown.cooldown`, `stabilizationWindow` and `maxStep` slow it down by design, and degraded data only allows scale-up.

## The agent does nothing

Check in this order.

1. **Is it enabled?** `spec.agent.enabled: true` on the policy, and the operator was started with `--llm-provider` other than `none`. For `anthropic`, the key must be present as `TIDEWATCH_LLM_API_KEY`; otherwise the log says `LLM provider requires an API key; agent disabled`. The metric `tidewatch_agent_investigations_total{result="skipped_no_provider"}` or `skipped_agent_disabled` tells you which.
2. **Was there a trigger?** The agent only wakes on a [trigger](concepts.md#the-agent-layer). With no breach, anomaly or event, there is nothing to investigate. For ops notes to trigger `ContextDue`, the note needs a time (RFC 3339 or `HH:MM UTC`) in the future.
3. **Look at the investigation result.** `tidewatch_agent_investigations_total{trigger,result}` and the TideWorkload `lastInvestigation` show how each ended.

### Skipped investigations

Every skipped investigation increments `tidewatch_agent_investigations_total` with a `result="skipped_..."` label. The investigator skips (`skipped_budget_exhausted`, `skipped_provider_unavailable`, `skipped_too_late`) also emit an `InvestigationSkipped` Event on the workloads. `skipped_no_provider`, `skipped_agent_disabled` and `skipped_policy_unavailable` are decided before an investigation starts and are visible only in the metric.

| Result | Cause | Fix |
| --- | --- | --- |
| `skipped_budget_exhausted` | The hourly token budget is used up. The baseline keeps scaling. | Raise `--agent-token-budget-per-hour` (`agent.tokenBudgetPerHour`), reduce noisy triggers, or wait for the next clock hour. The alert `TidewatchAgentBudgetExhausted` covers this. |
| `skipped_provider_unavailable` | The circuit breaker is open after repeated provider failures. | Check provider status, the key, quota, `--llm-base-url` and egress. The breaker retries after 2 minutes. |
| `skipped_too_late` | There was no time left to investigate before the predicted breach, or the incident waited too long in the queue. | Nothing to fix by itself, the baseline still scales. If frequent, reduce simultaneous triggers or raise `--agent-workers`. |
| `skipped_no_provider`, `skipped_agent_disabled`, `skipped_policy_unavailable` | No LLM configured, agent disabled in the policy, or the policy disappeared. | Fix configuration. |

### `no_tool_call`

An investigation that ends with reason `no_tool_call` is recorded as a `held` agent decision (`status.decisions` or `lastInvestigation`, with `reasons: [no_tool_call]`) and no proposal is made. It means the model answered with text instead of calling `propose_scaling` or `no_action`, even after being nudged once. This is common with small local models. Use a model with reliable tool calling, or a larger one. Other reasons you may see in the same place: `provider_error`, `deadline` (increase `investigationTimeout`), `token_cap`, `invalid_final` (the model's call failed validation), `low_confidence` (below `minConfidence`), `out_of_scope` (named a workload outside the incident), `no_action`.

### A proposal was made but nothing changed

- In `Manual` mode it is waiting: `kubectl tidewatch pending -A`. It expires after `approvalTimeout` (default 10m).
- The workload was already at or above the proposed floor (override is `max(baseline, override)`), or a guardrail clamped it; check the decision's `reasons`.
- The override window is capped at 2 hours and clipped to `maxReplicas`.

## Approvals

- `kubectl tidewatch approve` says `no TideWorkload has that pending approval`: wrong namespace (use `-n` or `-A`) or the proposal expired.
- Slack messages do not arrive: check the Secret name given to `--slack-webhook-secret`, that its key is `webhookUrl`, and the operator log for `Posting to Slack` or `Slack webhook rejected`. The URL is read at startup. Slack never blocks scaling.

## Metrics and dashboards

See [Observability](observability.md) for alerts and runbooks (`TidewatchOperatorDown`, `TidewatchCapacityShortfall`, `TidewatchEngineHeld`, and others). With the default secure metrics, scrapers need a ServiceAccount token bound to the `<release>-metrics-reader` ClusterRole.

## Helm

- Pods fail with `ImagePullBackOff` when installing from the repository path: the chart default image is published only on release; set `image.repository` and `image.tag`.
- After upgrading, new CRD fields are missing: Helm does not upgrade CRDs. Run `kubectl apply -f charts/tidewatch/crds`.
