# Changelog

All notable changes to Tidewatch are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- Benchmarks: published the headline results (418 runs, `claude-haiku-5-5`, 5 agent repeats, about USD 2.50) in `docs/benchmarks/headline`, with the raw `results.csv`, a results section in the README, and a list of where the agent loses. `make bench-replay` takes `REPLAY_PROVIDER` and an overridable `REPLAY_CONFIGS` so the agent panel can be added. The replay figure now includes the agent panel, and `make bench-replay` passes a spend cap (`REPLAY_MAX_USD`, default 1) so the paid replay can start.
- Operator: `TidePolicy` selects Deployments and the controller manages one `TideWorkload` per target, writing the scale subresource.
- Forecast engine: load is forecast from Prometheus with Holt-Winters and seasonal-naive models (`pkg/forecast`), with accuracy tracking and prediction intervals. Baseline replicas are computed ahead of time using a time-to-ready lookahead.
- Guardrails: cooldowns, maximum step, scale-down stabilization, min/max bounds, degraded-data handling (scale up only), and HPA conflict detection. Scale-down guardrails survive operator restarts.
- Agent: an optional LLM agent investigates triggers (forecast breach, anomaly, model disagreement, workload change, context due, over-provisioned) and proposes lift-only, time-boxed overrides (effective replicas = max(baseline, override), at most 2h). Supports Manual approval (Slack webhook notification, approve/reject) and Auto mode, with incident grouping, a priority queue, token budgets and a circuit breaker.
- Episodes: `TideEpisode` resources record past incidents and their scored outcomes, and similar episodes are retrieved as memory for later investigations.
- kubectl plugin: `kubectl tidewatch approve`, `reject` and `pending` for managing agent overrides.
- Benchmark suite: a trace-driven simulator (`sim/`), the `tidewatch-bench` CLI, HPA, KEDA, rule-based and oracle baselines, a real-cluster run on kind, and a report generator with significance tests (`make bench`, `make bench-report`).
- Helm chart (`charts/tidewatch`) with CRDs, RBAC, optional ServiceMonitor, and CI that lints, validates and installs it on kind.
- OpenAI-compatible LLM provider (in addition to Anthropic) for the agent and the benchmark.
- Operator metrics exposed in Prometheus format, including `tidewatch_blocked_decisions_total` (needed changes held or rejected by a guardrail, conflict or failed write).
- Tag-driven release workflow (multi-arch image and Helm chart on GHCR, draft GitHub release with `install.yaml`, kubectl plugin archives and checksums) and a PR image build check.

### Security

- A `TidePolicy` now selects workloads only in its own namespace. Naming other namespaces (`selector.namespaces`) needs the new operator flag `--allow-cross-namespace-policies` (chart value `operator.allowCrossNamespacePolicies`); otherwise those namespaces are ignored, reported in the policy's `NamespaceScope` condition and a Warning event, and TideWorkloads already created there are deleted. A `namespaceSelector` is evaluated against the policy's own namespace only, without listing other namespaces. TideWorkloads that claim a policy from another namespace, or lack the controller's policy label, no longer count toward that policy's `maxTotalReplicas`. **Upgrade note:** cross-namespace policies stop acting until the flag is set.
- `spec.prometheus.timeout` may not exceed 30s (CRD validation), and the engine clamps it to 30s regardless. **Upgrade note:** lower any `timeout` above 30s before upgrading; on clusters older than Kubernetes 1.30 (no CRD validation ratcheting) an existing policy that exceeds it cannot be updated or deleted until it is fixed. Responses larger than 16 MiB are rejected.
- A slow or unreachable Prometheus now delays only its own policy: each policy's reads run under a 30s deadline, a tick waits at most 2s for the policies it started, and a policy still running is skipped by later ticks (counted in `tidewatch_phase1_skipped_total`). `--workers` is now shared across policies.
- New operator flag `--allowed-prometheus-urls` (chart value `operator.allowedPrometheusURLs`) restricts the Prometheus URLs policies may use, by scheme, host:port and path prefix, including every redirect hop. A refused URL makes no request and is reported with reason `PrometheusURLNotAllowed`. Empty keeps today's behaviour (any URL), the operator logs a recommendation to set it, and the chart notes warn about it.
- Prometheus client errors (which can include response bodies) no longer appear in TideWorkload or TidePolicy status; status says "Prometheus query failed; see operator logs" and the detail goes to the operator log, at error level at most once a minute per policy.
- Container base images (builder and distroless) are pinned by multi-arch digest, as is the devcontainer image.
- CI and script downloads are pinned and verified: Helm version in the release workflow, SHA-256 checks for promtool and kubeconform, pinned kube-prometheus-stack chart in `hack/demo.sh`, and pinned, checksummed kind, kubebuilder and kubectl in the devcontainer.
- Python dependencies for the benchmark report and the docs build are locked with hashes (`requirements.in` compiled to `requirements.txt`) and installed with `--require-hashes`.
- The operator and `tidewatch-bench` warn at startup when an API key is configured and the LLM base URL is plain `http` to a non-loopback host.
- Chart: verified TLS for metrics scraping via `metrics.certManager.enabled` or `serviceMonitor.tlsCA.*` (the default still skips verification); trade-off documented.
- Docs: the data sent to the LLM provider now lists event messages, ConfigMap notes and full image references.
- Approver identity is verified: a `ValidatingAdmissionPolicy` (Helm values `approvals.enforceIdentity`, default true, and `approvals.forceRender`; also `config/admission`) rejects a `tidewatch.dev/approve` or `tidewatch.dev/reject` annotation unless the text after its first `@` is the caller's Kubernetes username. The minimum supported Kubernetes version is now 1.30. `kubectl tidewatch approve|reject` now uses the caller's username from a `SelfSubjectReview` instead of `$USER`. The engine ignores approver names over 253 bytes and strips control and format characters.
- The Slack webhook URL is trimmed and validated (https, host present) at startup, and is no longer written to logs when building the request fails.
- Go toolchain pinned to go1.26.12 (go.mod `toolchain` line) so release binaries get the patched standard library; golang.org/x/net, google.golang.org/grpc, OpenTelemetry and prometheus/prometheus bumped to fixed versions.

### Changed

- `TidewatchEngineHeld` now alerts on blocked changes (`tidewatch_blocked_decisions_total`) instead of every held decision, so right-sized workloads no longer trigger it. The alert rules have `promtool test rules` unit tests in CI.
- The chart renders the Slack Secret Role only when `operator.slackWebhookSecret` is set, limited to that Secret by `resourceNames`. The kustomize manifests no longer grant `get` on all Secrets; Slack access is an opt-in `slack_secret_role.yaml`.
- `tidewatch-bench --provider openai` requires `--base-url`, and refuses api.openai.com without `--price-in`/`--price-out`, so a run cannot reach the paid API without a spend cap.
- The OpenAI-compatible provider retries with `max_completion_tokens` when a server rejects `max_tokens`.
- CI pins Helm and kind to explicit versions (kind with a SHA-256 check) and runs the benchmark report tests.

### Fixed

- `tidewatch_override_active`, `_override_replicas`, `_override_expiry_timestamp_seconds` and `tidewatch_agent_pending_approvals` are refreshed every tick, also while Prometheus is unreachable. `tidewatch_observed_load` and `tidewatch_capacity_ratio` are removed when there is no reading instead of keeping their last value.
- With the NoMemory ablation the `episodeRefs` field of a proposal is ignored.
- Documentation: `maxTotalReplicas` is a per-policy budget, only investigator skips emit `InvestigationSkipped` Events, the operator Deployment name in the log command, and the pre-release chart install now overrides the image.

## [0.1.0]

Not yet released.
