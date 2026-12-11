# FAQ

## How is this different from HPA or KEDA?

HPA and KEDA are reactive: they look at current load (or a queue length) and add replicas after it rises, and the new pods then spend their startup time before they can serve. For workloads with slow-starting pods and sharp surges, that lag is the lost minutes. Tidewatch forecasts load and requests replicas early enough, using the measured time-to-ready, that capacity is ready when the load arrives. It also keeps a reactive floor (the current load), so it never plans below what is needed now.

On top of that, the optional agent can read context a metric cannot carry, such as an ops note about a flash sale, and prescale for it. HPA and KEDA remain a good fit for load that cannot be forecast and pods that start quickly. Do not run Tidewatch and an HPA on the same workload: Tidewatch detects the HPA and refuses to scale that workload (`Conflict`). The repository includes a benchmark that compares all of them on the same traces, see [Benchmarks](benchmarks/README.md).

## Does it need an LLM?

No. The forecast-driven baseline is the autoscaler and works with no LLM and no API key; the agent is off by default. The agent is an add-on for situations the forecast cannot see coming.

## What if the LLM is wrong or prompt-injected?

The design assumes it can be. The agent's only possible output is a proposed minimum replica floor for workloads in the incident, with an end time at most 2 hours away. It has no tool that scales down, changes configuration, or touches anything else. Everything it proposes goes through the same guardrails as the baseline (`maxReplicas`, max step, cooldowns, `maxTotalReplicas`). In `Manual` mode a human must approve first, and proposals below `minConfidence` are discarded. So the worst outcome of a wrong or manipulated agent is extra replicas for a bounded time (up to your configured maximums), not an outage. Event messages, ops notes and metric labels are passed to the model as data, with an instruction to ignore instructions inside them, and you can drop event text with `redactEventMessages: true`. Slack messages escape control characters. See [Concepts](concepts.md#safety-guarantees).

## What data leaves the cluster?

Only when an agent investigation runs, and only the tool results described in [The agent](agent.md#what-data-is-sent-to-the-llm-provider): names, metric and forecast numbers, truncated event messages, your ops notes. With a local OpenAI-compatible model (Ollama, vLLM) nothing leaves your network. With the agent disabled, nothing is sent anywhere.

## Which targets are supported?

Any kind with a scale subresource that you list in `selector.kinds`. The default RBAC covers Deployments and StatefulSets, and Deployments are what the demo and end-to-end tests use. Other kinds (for example Argo Rollouts) need RBAC rules for them, and a few Deployment-specific details, such as the dashboard's ready-replicas panel, apply to Deployments only.

## Which metrics can I use?

Any PromQL query that returns one series per workload, set in `load.profiles.<name>.query`, together with `targetPerReplica` in the same units. Request rate is the common choice. The agent's `query_metrics` tool can run other queries in the incident's namespaces, but only the policy's load query is forecast.

## How much history does it need?

Seasonal forecasting works best with at least a few cycles of your seasonality (the default is a 24h cycle and 7 days of history). Until a model has a track record Tidewatch trusts seasonal naive, and the reactive floor always applies. Run in `Shadow` mode first to see how well it would have done.

## Is it safe to try on a production cluster?

Start with `mode: Shadow`, which changes nothing, and read `kubectl get tideworkloads` and each workload's `status.decisions`. Switch to `Active` per policy when the forecasts look right, and keep the agent on `Manual` approval until you trust it. You can pause any workload with the `tidewatch.dev/paused: "true"` annotation, and `operator.dryRun=true` stops all writes. Tidewatch is alpha software (see the README), so treat it accordingly.

## Can the agent scale down or save money?

No. Overrides only lift. Scale-down is done only by the baseline, under its scale-down guardrails.

## What does it cost?

The operator is a single small Deployment. LLM spend is capped by `--agent-token-budget-per-hour` (default 200000 tokens). One measured demo run cost about $0.03 on Haiku 5.5; see [Cost](agent.md#cost). Local models cost nothing per token.

## Where are benchmark results?

[docs/benchmarks](benchmarks/README.md) describes the methodology and how to reproduce. Results with the agent are pending, and no numbers are claimed yet.
