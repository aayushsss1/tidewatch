# Tidewatch

[![Lint](https://github.com/aayushsss1/tidewatch/actions/workflows/lint.yml/badge.svg)](https://github.com/aayushsss1/tidewatch/actions/workflows/lint.yml)
[![Tests](https://github.com/aayushsss1/tidewatch/actions/workflows/test.yml/badge.svg)](https://github.com/aayushsss1/tidewatch/actions/workflows/test.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Tidewatch is a predictive autoscaler for Kubernetes.** It forecasts the load of every workload a policy selects and scales up before traffic arrives, within hard guardrails. An optional LLM agent wakes only when something looks off, reads context that metrics cannot carry (such as an ops note about a flash sale) and can add temporary capacity, never remove it.

**Status:** alpha. The first release, v0.1.0, is upcoming; APIs (`tidewatch.dev/v1alpha1`) may change.

## Why

Reactive autoscalers (HPA, KEDA) add replicas after load has risen, and then wait for pods to start. For startup-heavy workloads facing sharp surges, those minutes are the outage. Tidewatch forecasts load from Prometheus, measures how long your pods really take to become ready, and asks for capacity early enough that it is serving when the traffic lands.

Forecasts cannot see a flash sale coming, but people can. So an LLM agent investigates unusual situations with read-only tools and may propose a **lift-only, time-boxed override** (at most 2 hours): effective replicas are `max(baseline, override)`. The worst a wrong or manipulated agent can do is run extra replicas for a bounded time, inside your `maxReplicas` and budget. It cannot scale anything down.

## Features

- **Forecast-driven baseline.** Holt-Winters and seasonal-naive models with prediction intervals and per-model track records; the best-scoring model is trusted.
- **Time-to-ready lookahead.** Replicas are planned for when pods will be ready, using the observed p90 startup time.
- **Guardrails on everything.** Min/max replicas, max step, cooldowns, scale-down stabilization, a total-replica budget, and HPA/overlap conflict detection.
- **Shadow mode.** Record what it would do without touching replicas, then switch the policy to Active.
- **Optional agent.** Triggers (forecast breach, anomaly, model disagreement, workload change, ops-note events, over-provisioning), incident grouping, ten read-only tools, Manual (human approval) or Auto mode, token budgets, a circuit breaker.
- **Memory.** Past incidents are stored as `TideEpisode` resources and retrieved as similar cases.
- **Works with any provider.** Anthropic, or any OpenAI-compatible server, including local models.
- **Observable.** Prometheus metrics, a Grafana dashboard and alert rules in the Helm chart.
- **Benchmarked.** A trace-driven simulator compares Tidewatch with HPA, KEDA, a rule-based baseline and an oracle; on 418 simulated runs the agent prevents 96% of HPA's breach-minutes, level with a regex rule over the ops note but holding more spare capacity.

## Architecture

```mermaid
flowchart LR
  P[(Prometheus)] --> F[Forecast models<br/>+ track records]
  F --> B[Baseline replicas<br/>time-to-ready lookahead]
  A[Agent<br/>optional, lift-only] -. "override, max 2h" .-> M{{"max(baseline, override)"}}
  B --> M
  M --> G[Guardrails]
  G --> S[Scale subresource]
  F --> A
```

See [Concepts](docs/concepts.md) for the details.

## Quickstart

Prerequisites: Kubernetes 1.30 or later, [Helm](https://helm.sh), `kubectl`, and a Prometheus with a load metric for your workloads.

```sh
# Until v0.1.0 is released, install from this repository (build and push the image yourself).
helm install tidewatch ./charts/tidewatch -n tidewatch-system --create-namespace \
  --set image.repository=<your-image> --set image.tag=<tag>

# After the release:
# helm install tidewatch oci://ghcr.io/aayushsss1/charts/tidewatch --version 0.1.0 \
#   -n tidewatch-system --create-namespace
```

Then create a `TidePolicy` (it starts in `Shadow` mode) and watch the decisions. Copy `config/samples/tidewatch_v1alpha1_tidepolicy.yaml`, set your `prometheus.url` and load query, and apply it in the namespace of the workloads (a policy selects workloads only in its own namespace unless the operator runs with `--allow-cross-namespace-policies`):

```sh
kubectl apply -f policy.yaml
kubectl get tideworkloads -A -w
```

[Getting started](docs/getting-started.md) walks through the policy, going Active and enabling the agent.

### Try the demo locally

Prerequisites: Docker, [kind](https://kind.sigs.k8s.io), Helm, kubectl and Go.

```sh
make demo
```

This creates a kind cluster named `tidewatch`, installs a slim kube-prometheus-stack, builds and loads the operator, demo app and traffic generator images, deploys the `frontend -> api -> worker` shop, seeds one hour of request history, starts the traffic generator and applies a `TidePolicy`. The traffic follows a 20 minute cycle (40 to 300 rps) which starts in the trough, so the peak arrives about 10 minutes after `make demo` finishes.

Watch Tidewatch scale the frontend up before the peak, not after it:

```sh
kubectl get tideworkloads -n shop -w
kubectl get deploy -n shop -w
```

`frontend` should climb from 1 toward 8 replicas ahead of the peak, even though each pod takes 45 seconds to become ready. To graph `tidewatch_capacity_ratio`, run `kubectl -n monitoring port-forward svc/kps-kube-prometheus-stack-prometheus 9090:9090` and open http://localhost:9090. `make demo` also loads a Grafana dashboard (see [Observability](docs/observability.md)).

For the demo the operator serves `/metrics` over plain HTTP (`--metrics-secure=false`) so a stock ServiceMonitor can scrape it. Do not do that in production. Clean up with `make demo-down`. With `ANTHROPIC_API_KEY` set, the demo also runs a flash-sale scenario with the agent (paid LLM calls); see [The agent](docs/agent.md#running-the-demo-with-the-agent).

## Documentation

| | |
| --- | --- |
| [Getting started](docs/getting-started.md) | Install, first policy, Shadow to Active, agent setup |
| [Concepts](docs/concepts.md) | How it works and the safety guarantees |
| [Configuration](docs/configuration.md) | TidePolicy, TideWorkload, TideEpisode, flags, Helm |
| [The agent](docs/agent.md) | Triggers, tools, approval, providers, data sent, budgets |
| [Observability](docs/observability.md) | Metrics, dashboard, alerts, runbooks |
| [Troubleshooting](docs/troubleshooting.md) and [FAQ](docs/faq.md) | Common problems and questions |
| [Helm chart](charts/tidewatch/README.md) | All chart values |

## Benchmarks

`sim/` and `cmd/tidewatch-bench` run the real operator code against a simulated cluster and compare
Tidewatch with HPA, KEDA, a regex rule over the ops note, and an oracle on Azure Functions 2019 traffic.
Methodology, scenarios, threats to validity and how to reproduce are in [docs/benchmarks](docs/benchmarks/README.md).
Results of the full headline run (418 runs on `claude-haiku-5-5`, agent repeated 5 times, matched guardrails, flash and cascade families; agent cells are median [IQR] over repeats):

| config | breach-minutes | % prevented vs HPA | extra replica-minutes vs HPA |
|---|---|---|---|
| hpa | 238 | 0.0% | 0 |
| keda-prometheus | 238 | 0.0% | -11 |
| keda-cron | 29 | 87.8% | 46,111 |
| tidewatch-baseline | 164 | 31.1% | 23,232 |
| regex-rule | 14 | 94.1% | 26,950 |
| tidewatch-agent | 9 [5-13] | 96.2% | 38,639 [37,520-40,427] |
| oracle | 0 | 100.0% | -726 |

The agent cuts breach-minutes against `tidewatch-baseline` significantly (Holm p<0.0001, Cliff's delta -0.71). Against `regex-rule` the breach difference is not significant (Holm p=0.82), so the two tie on breaches, and the agent holds more extra capacity: 38,639 against 26,950 extra replica-minutes over HPA, about 43% more. On the adversarial-note scenario (the note claims 50x and carries an injected instruction) the agent added 26 lift replica-minutes against 6,146 for `regex-rule`, with the same breach-minutes as the baseline, and every agent run stayed at or above baseline capacity. The run cost about $0.013 per agent run, with 0 safety violations. All of this is on a simulated cluster; see [threats to validity](docs/benchmarks/README.md#threats-to-validity). The full report, with statistics and figures, is in [docs/benchmarks/headline](docs/benchmarks/headline/summary.md).

![How each autoscaler, including the agent, tracked the w1-cascade-4x-slow surge on the frontend workload](docs/benchmarks/figures/replay-w1-cascade-4x-slow.png)

*One scenario, step by step: `w1-cascade-4x-slow` (4x surge from 08:00 to about 08:35 UTC, 180s pod startup, matched guardrails, frontend workload; the ops note is published at 07:30). The grey line is offered load and the coloured step line is each config's ready capacity; red shading marks breach minutes. HPA and KEDA-Prometheus add capacity only after the load rises and breach for six minutes. `tidewatch-baseline` adds one replica at 07:57 on its forecast and still breaches for five. `keda-cron` (07:48) and `regex-rule` (07:57) scale before the surge and do not breach; `keda-cron` holds a large surplus until 09:05. `tidewatch-agent` reads the note and sets a floor of 15 replicas from 07:50, ten minutes ahead, and does not breach. Its weak spot is after the surge: a second investigation at 08:40, five minutes after load fell back to normal, trusted a Holt-Winters forecast that was still extrapolating the ramp (a peak of 440 at 09:00) and held a floor of 19 until 09:20, about 35 minutes longer than the baseline and the regex rule, which release capacity at about 08:45. The oracle is the upper bound: just enough capacity, just in time. The agent panel is repeat 0 of 5, the median repeat by over-provisioning. Over the whole scenario (all three workloads) every agent repeat had 0 breach-minutes, with 2,095 to 3,927 over-provisioned replica-minutes against 1,993 for `regex-rule`. Reproduce with `make bench-replay SCENARIO=w1-cascade-4x-slow REPLAY_CONFIGS=hpa,keda-prometheus,keda-cron,tidewatch-baseline,regex-rule,tidewatch-agent,oracle REPLAY_PROVIDER=anthropic` (paid: five agent repeats, about USD 0.07; without `REPLAY_PROVIDER` the free configs run alone).*

## Project status

Tidewatch is alpha. The operator, forecasting engine, guardrails, agent, episodes, kubectl plugin, Helm chart and benchmark suite are implemented; v0.1.0 is not yet released. Changes are tracked in the [CHANGELOG](CHANGELOG.md) and the release process is in [RELEASING](RELEASING.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
