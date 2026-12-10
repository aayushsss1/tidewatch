# Changelog

All notable changes to Tidewatch are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- Operator: `TidePolicy` selects Deployments and the controller manages one `TideWorkload` per target, writing the scale subresource.
- Forecast engine: load is forecast from Prometheus with Holt-Winters and seasonal-naive models (`pkg/forecast`), with accuracy tracking and prediction intervals. Baseline replicas are computed ahead of time using a time-to-ready lookahead.
- Guardrails: cooldowns, maximum step, scale-down stabilization, min/max bounds, degraded-data handling (scale up only), and HPA conflict detection. Scale-down guardrails survive operator restarts.
- Agent: an optional LLM agent investigates triggers (forecast breach, anomaly, model disagreement, workload change, context due, over-provisioned) and proposes lift-only, time-boxed overrides (effective replicas = max(baseline, override), at most 2h). Supports Manual approval (Slack webhook notification, approve/reject) and Auto mode, with incident grouping, a priority queue, token budgets and a circuit breaker.
- Episodes: `TideEpisode` resources record past incidents and their scored outcomes, and similar episodes are retrieved as memory for later investigations.
- kubectl plugin: `kubectl tidewatch approve`, `reject` and `pending` for managing agent overrides.
- Benchmark suite: a trace-driven simulator (`sim/`), the `tidewatch-bench` CLI, HPA, KEDA, rule-based and oracle baselines, a real-cluster run on kind, and a report generator with significance tests (`make bench`, `make bench-report`).
- Helm chart (`charts/tidewatch`) with CRDs, RBAC, optional ServiceMonitor, and CI that lints, validates and installs it on kind.
- OpenAI-compatible LLM provider (in addition to Anthropic) for the agent and the benchmark.
- Operator metrics exposed in Prometheus format.
- Tag-driven release workflow (multi-arch image and Helm chart on GHCR, draft GitHub release with `install.yaml`, kubectl plugin archives and checksums) and a PR image build check.

## [0.1.0]

Not yet released.
