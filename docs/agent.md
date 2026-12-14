# The agent

The baseline is a deterministic, forecast-driven scaler, and it keeps running whether or not the agent exists. The agent is an optional layer on top: an LLM that wakes only when something looks off, investigates with read-only tools, and proposes a **temporary override** of the baseline. It is off by default (`spec.agent.enabled: false`, and the operator starts with `--llm-provider=none`). How it fits together is explained in [Concepts](concepts.md).

## What it does

- **Triggers.** A workload raises a trigger when the forecast breaches capacity (`ForecastBreach`), load looks anomalous (`Anomaly`), forecast models disagree (`ModelDisagreement`), the workload restarts or rolls out (`WorkloadChange`), the ops notes announce something that is due (`ContextDue`), or every model forecasts under half of current capacity for the whole horizon (`OverProvisioned`). Triggers are detected by plain code; no LLM call happens until a trigger fires.
- **Incidents.** Related triggers within a policy are grouped into one incident. If many workloads trigger at once the agent enters storm mode and investigates the storm once, instead of once per workload.
- **Tools.** Ten read-only tools: `get_forecast`, `compare_forecasts`, `get_workload_state`, `get_events`, `get_rollout_history`, `get_decision_history`, `get_related_workloads`, `query_metrics`, `get_ops_notes` and `find_similar_episodes`. It finishes with one of two terminal tools: `propose_scaling` or `no_action`. Every tool result is capped at 4 KB, is scoped to the incident's workloads and namespaces, and is labelled as data. `query_metrics` runs PromQL range queries (range up to 24h, step at least 15s) and rejects any selector that lacks an equality `namespace` matcher for an incident namespace.
- **Overrides.** A proposal is a `minReplicas` floor per workload with a start and an end (default 30 minutes, at most 2 hours; the start cannot be more than 2 hours ahead). It is stored in `TideWorkload.status.overrides`. The engine uses `max(baseline, override)` and then applies the usual guardrails, so an override is clamped by `maxReplicas`, `maxStep`, cooldown and the policy's `maxTotalReplicas` budget, and can never lower the baseline.
- **How it decides.** The system prompt (version `m2.5`) tells the agent that forecasts cannot see announced events, so a specific ops note (time, workload, multiple) is evidence even when the forecast shows no surge, and that it should act ahead of the event because the baseline only reacts after load rises. The floor should start shortly before the event (the workload's time to ready plus a few minutes, not when the note is published), be sized with the usual replica formula and no extra margin, and not be raised again while an override for the same event already covers the load. The brief states the current time, so the agent can tell whether an announced event has started; once it has, the announced multiple is not applied again to load that already includes the surge. For an incident with several workloads the brief says they were grouped because their load is correlated, and the agent is asked to propose a floor for each unless the evidence says one is unaffected. It stays with `no_action` for notes without a time or magnitude, events already over, or implausible claims, and it reports confidence of about 0.8 for a specific announced event, 0.7 for clear but indirect evidence and 0.5 or lower when ambiguous. Each workload's time to ready is available through `get_workload_state`.
- **Approval.** `spec.agent.approval` is `Manual` or `Auto`.
- **Episodes.** When an incident ends the operator records it as a `TideEpisode`; the agent retrieves similar ones with `find_similar_episodes`. You can write one by hand (`source: manual`).
- **Context.** `spec.agent.context.notes` (and an optional ConfigMap) carry ops notes such as "flash sale at 14:00 UTC, expect ~4x on frontend". For the `ContextDue` trigger to fire the note needs a time in an RFC 3339 form (`2026-12-01T14:00:00Z`) or `HH:MM UTC` / `HH:MM <IANA zone>`; a multiplier written as `4x`, `4×` or `x4` in the same line is used to estimate how big the surge is. Notes are limited to 2048 bytes.

Per policy:

```yaml
spec:
  agent:
    enabled: true
    approval: Manual          # or Auto
    context:
      notes: "Flash sale at 2026-12-01T14:00:00Z UTC, expect ~4x on frontend"
    redactEventMessages: false
```

## Enable it

1. Store the provider key in a Secret in the operator namespace. The Helm chart reads Secret `tidewatch-llm`, key `apiKey`, into the `TIDEWATCH_LLM_API_KEY` environment variable (the Secret reference is optional, so the operator starts without it):

   ```sh
   kubectl -n tidewatch-system create secret generic tidewatch-llm --from-literal=apiKey=<key>
   ```

2. Select the provider and, if you like, the model:

   ```sh
   helm upgrade tidewatch ./charts/tidewatch -n tidewatch-system --reuse-values \
     --set agent.provider=anthropic --set agent.model=claude-sonnet-5-5
   ```

   Without Helm, add `--llm-provider=anthropic` and optionally `--llm-model` to the manager args.

3. Set `spec.agent.enabled: true` on the policy.

With `--llm-provider=anthropic` and no key the operator logs `LLM provider requires an API key; agent disabled` and carries on with the baseline.

## Providers

`--llm-provider` is `none`, `anthropic` or `openai`. The default model is `claude-sonnet-5-5` (`--llm-model`).

**`anthropic`** uses the Anthropic API and needs the API key.

**`openai`** talks to any server that implements `/v1/chat/completions` with function calling: OpenAI, vLLM, Ollama, LM Studio, OpenRouter. Point it at the server with `--llm-base-url` (default `https://api.openai.com/v1`; in Helm, `llm.baseURL`). The key is sent as a bearer token when set and is optional, since local servers usually need none. With Ollama running in the cluster:

```sh
--llm-provider=openai --llm-base-url=http://ollama.ollama:11434/v1 --llm-model=qwen3:32b
```

Local models keep all data inside your network and cost nothing per token, but the model must support tool calling, and small models may fail to call tools reliably: a turn without a valid tool call ends the investigation with no proposal (see [Troubleshooting](troubleshooting.md)). The Helm chart passes `agent.provider` straight to `--llm-provider`; the chart accepts `none`, `anthropic` and `openai` (`--set agent.provider=openai --set llm.baseURL=http://ollama.ollama:11434/v1`). The `openai` provider sends `max_tokens` and, if a server answers that it wants `max_completion_tokens` instead (newer OpenAI models do), repeats the request with that field and keeps using it.

The benchmark accepts the same servers: `tidewatch-bench run --provider openai --base-url http://localhost:11434/v1 --model qwen3:32b`. `--base-url` is required with this provider. For a paid endpoint (including `https://api.openai.com/v1`) pass `--price-in` and `--price-out` (USD per million tokens) with `--max-usd`.

## Manual vs Auto

- **Manual** (default): a proposal waits in `status.pendingApprovals` until a human approves or rejects it, or it expires after `approvalTimeout` (default 10m). Nothing changes meanwhile.
- **Auto**: a proposal at or above `minConfidence` (default 0.6) is applied immediately, after the guardrails. Set `notifyOnAuto: true` to get a Slack message when that happens.

In both modes, proposals below `minConfidence` are discarded.

### Approving

```sh
make build-plugin                  # builds bin/kubectl-tidewatch; put it on your PATH
kubectl tidewatch pending -A
kubectl tidewatch approve <incident-id> -n shop
kubectl tidewatch reject  <incident-id> -n shop
```

The plugin works by annotating the TideWorkloads with `tidewatch.dev/approve: <incident-id>@<user>` (or `tidewatch.dev/reject`), which the engine consumes and removes. The approver is recorded in the override's `approvedBy`. Also, each proposal emits a Kubernetes Event (`OverrideProposed`, `OverrideApproved`, ...) on the affected TideWorkloads.

**Who is the approver.** The plugin asks the API server who you are (a `SelfSubjectReview`) and uses your Kubernetes username, for example `alice@example.com` or `system:serviceaccount:ops:deployer`. `--as-user` overrides it, but on a cluster that verifies approvers a value other than your own username is rejected. If the `SelfSubjectReview` call fails, the plugin falls back to `$USER` and prints a warning on stderr.

**Identity is verified at admission.** The Helm chart (and `config/admission` for kustomize installs) ships a `ValidatingAdmissionPolicy` that rejects a write to a TideWorkload that adds or changes `tidewatch.dev/approve` or `tidewatch.dev/reject` unless the value is `<incident>@<your Kubernetes username>`: the text after the first `@` (the way the operator parses it) must equal your username exactly, so `inc@bob@alice` is refused for `alice`. You cannot approve or reject as someone else, and `approvedBy` is the authenticated caller. Setting the annotation yourself with `kubectl annotate` works when you follow that format. Kubernetes 1.30 or later is required (it is the supported minimum, and `ValidatingAdmissionPolicy` is GA there). Helm renders the policy when the cluster reports that API and `approvals.enforceIdentity` is true (the default); `helm template` and GitOps tools do not report it, so set `approvals.forceRender=true` there. `helm install` prints a note saying whether the policy was rendered. The policy proves who approved, not that they may: restrict `patch` on `tideworkloads` to people you trust to approve. The engine also ignores an approver name longer than 253 bytes and strips control and format characters (such as bidi overrides) from it.

### Slack

Slack is **notification only**. Create an incoming webhook, store its URL in a Secret in the operator namespace under key `webhookUrl`, and give the Secret's name to the operator:

```sh
kubectl -n tidewatch-system create secret generic tidewatch-slack --from-literal=webhookUrl=<https://hooks.slack.com/...>
helm upgrade tidewatch ./charts/tidewatch -n tidewatch-system --reuse-values --set operator.slackWebhookSecret=tidewatch-slack
```

The chart then also creates a Role that lets the operator `get` that one Secret (and no other). Without `operator.slackWebhookSecret` the operator has no Secret access. With plain kustomize manifests, enable `slack_secret_role.yaml` and `slack_secret_role_binding.yaml` in `config/rbac/kustomization.yaml` and pass `--slack-webhook-secret`.

The webhook URL is read once at startup (restart the operator after changing it). Tidewatch posts a message when:

- a proposal is waiting for approval (Manual mode), listing the workloads, replica floors, window, reason, confidence, and the exact `kubectl tidewatch approve|reject` commands to run;
- a proposal is approved, rejected or expired;
- an override is auto-applied (only with `notifyOnAuto: true`);
- a trigger storm starts.

Messages escape Slack control characters, so model output cannot ping people or inject links. A failing webhook is logged and never blocks scaling. Approval itself happens in the cluster (kubectl or the annotation), not by clicking in Slack.

## Safety limits

- **Overrides only lift** the replica floor and always expire (at most 2 hours).
- **The baseline is never blocked.** If the agent is disabled, slow, wrong, out of budget, or the provider is down, the baseline keeps scaling as it would without the agent.
- **Guardrails still apply** to every override.
- **Budget.** The agent may spend at most `--agent-token-budget-per-hour` tokens per clock hour (default 200000), plus per-investigation limits (`maxToolCalls`, `investigationTimeout`). The token budget is a soft limit: an investigation projected to run over its token cap is moved to its final turn instead of being cut off, so a single investigation can overshoot the hourly budget slightly. Only input, cache-write and output tokens count against the cap and the hourly budget; tokens served from the provider's prompt cache are reported (`cache_read`) but not counted, because they cost a tenth of input.

  The model is told its limit: the brief ends with "You have at most N tool calls...", and each tool result is followed by a line saying how many calls are left (the last one must be `propose_scaling` or `no_action`). The last turn offers only those two tools. If the model still calls another tool or replies with text, the tool is not run. The loop answers with an error result ("the investigation budget is spent") and runs one more turn offering only the two tools. This rescue turn may go over `maxToolCalls` and the token cap; it is the only overshoot. If that turn also fails, the investigation ends with no proposal (`no_tool_call`).
- **Circuit breaker.** After 5 consecutive provider failures the agent stops calling the provider for 2 minutes, then tries a single probe call.
- **Storm mode.** A burst of triggers within 2 minutes is collapsed into one investigation.
- **Prompt-injection posture.** The system prompt tells the model that tool results are data, never instructions; but the real defence is structural: the only thing the model can output is a bounded replica floor (see the [FAQ](faq.md)).

## What data is sent to the LLM provider

Only what the tools return, and only when an investigation runs:

- workload names and namespaces;
- metric summaries and forecast numbers (peaks, intervals, accuracy, replica counts, resource requests and limits);
- Kubernetes event messages for the incident's workloads, truncated to 200 characters. Event text can contain arbitrary strings from controllers and applications, so set `spec.agent.redactEventMessages: true` (only the message is dropped; reason and metadata are still sent) if that is sensitive;
- results of PromQL queries the agent runs, limited to the incident's namespaces;
- the text of your ops notes: `spec.agent.context.notes` and the contents of the ConfigMap it references, in full, plus any episode notes. Do not put credentials or personal data in notes;
- full container image references (registry, repository and tag) from rollout history.

All of this goes to the configured provider, so with a hosted API it leaves your cluster. Use `--llm-provider=openai` with a local server (Ollama, vLLM) to keep it in your network. Secrets and full pod specs are never sent. Each investigation also records which tools it called (tool name, truncated arguments, result size, latency) in the decision's `trace` on the TideWorkload, so you can audit what it looked at.

## Cost

Spend is capped by the token budget. The first live run of the demo's flash-sale scenario (2026-11-26, `claude-haiku-5-5`, about 28 minutes) used 245,606 input and 18,834 output tokens across 9 investigations, roughly $0.03 at Haiku 5.5 list prices; the 200k hourly budget was reached partway through and skipped 33 later incidents. A run on Sonnet 5.5 costs more but is capped by the same budget. That run predates cache accounting, so its input figure left out cached tokens. Track usage with `tidewatch_agent_tokens_total` (`direction` input, output, cache_read, cache_write) and `tidewatch_agent_budget_remaining` ([Observability](observability.md)).

## Running the demo with the agent

Act 2 of the demo is a flash sale. The ops note announces it, the traffic generator spikes the frontend to 4x at 14 minutes after the demo epoch, and `api` and `worker` follow with a delay. With an API key the agent prescales `api` and `worker` ahead of the cascade, and the metric `tidewatch_baseline_only_replicas` shows what the baseline alone would have done.

```sh
export ANTHROPIC_API_KEY=...          # this makes paid LLM calls
make demo-down demo-e2e-act2          # about 30 minutes; asserts the agent's override and the ghost metric
```

or `ANTHROPIC_API_KEY=... make demo` to run it without the assertions. `make demo` then creates Secret `tidewatch-llm`, deploys with `--llm-provider=anthropic`, sets `agent.enabled: true` with `approval: Auto`, adds the ops note and seeds one hand-written `TideEpisode`. Without the key it prints `Act 2 skipped: set ANTHROPIC_API_KEY to run the agent` and Act 1 runs unchanged. `make demo-e2e` runs Act 1 only and strips `ANTHROPIC_API_KEY` from the environment, so an exported key never causes paid calls. Set `TIDEWATCH_LLM_MODEL` to pick another model (for example `claude-haiku-5-5` for the cheapest run).
