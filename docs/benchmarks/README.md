# Tidewatch benchmarks

This directory documents the Tidewatch benchmark simulator and holds committed results, one
sub-directory per run. The claim being tested:

> An agent that can only lift replicas prevents X% of SLO-breach minutes in flash sales and
> cascades. It costs Y extra replica-minutes and $Z of LLM spend, compared with HPA, the Tidewatch
> baseline alone, a regex rule over the ops note, and an oracle.

The simulator lives in `sim/` and the runner in `cmd/tidewatch-bench`. Results of the
headline run are in [Results](#results).

## Results

Headline run: [headline/summary.md](headline/summary.md) (report, statistics and figures), rendered from
[headline/results.csv](headline/results.csv) with `make bench-report CSV=docs/benchmarks/headline/results.csv OUT=docs/benchmarks/headline`.

| | |
|---|---|
| Date | 2026-12-14 |
| Code | commit `dc1ce4a` |
| Prompt version | `m2.5` |
| Model | `claude-haiku-5-5` |
| Runs | 418, agent repeated 5 times |
| Agent cost | USD 2.50 in total, about USD 0.013 per run |
| Safety | 0 safety violations, 0 skipped steps |

Matched guardrails, flash and cascade families: the agent has 9 [5-13] breach-minutes (96.2% fewer than HPA's 238),
against 14 for `regex-rule` and 164 for `tidewatch-baseline`. The difference from `regex-rule` is not
significant (Holm p=0.82); the agent holds 38,639 extra replica-minutes over HPA against 26,950 for `regex-rule`.

### Where the agent loses

From reading the agent transcripts of this run:

- Mid-surge re-raise. Holt-Winters extrapolates the surge's ramp (forecast peak about 650-690 against a real peak of about 480), and the agent raises the floor to about 28-31 for up to an hour, after the event ends.
- It sizes the announced multiple from the forecast peak instead of normal load (for example 5 x 118 instead of 5 x 90).
- It starts earlier than the regex rule: median override lead 300-570s against 180-360s. Earlier starts cost extra replica-minutes.
- `b-wrong-time`: when the note's time is wrong and load is already 3x before the stated time, 2 of 5 runs applied the multiple to that load again (floor 36 instead of about 13). There were no breaches, only extra capacity.

## Methodology

### What is real and what is simulated

The simulator reuses the operator code. An in-process envtest API server hosts the Deployment,
TidePolicy and TideWorkload objects. The real policy controller, engine, agent runner,
investigator, tools and override store run against it. Only the world is simulated:

- a fake clock, advanced one step (1 minute) at a time;
- `SimCluster`, which implements the scale client: pods with a startup delay, a fixed per-pod
  capacity (requests per second), and ready and desired replica counts;
- `SimProm`, which serves each workload's load series and answers the agent's `query_metrics`
  calls. It returns only data at or before the simulated now, so no config sees future data.
  Only the request-rate series (`http_requests_total`, through `rate`, `irate` and `sum`)
  exists in the simulator. Any other query (a latency histogram, `increase(...)`, another
  metric) returns no data, so the agent cannot see latency, errors or resource metrics here.

The clock is frozen while an investigation runs, so LLM latency does not affect the simulation.

### SLO model

Evaluated every step, per workload:

- breach-minute: offered load exceeds ready replicas x pod capacity;
- needed replicas: `ceil(load / (capacity x headroom))`, floored at 1;
- replica-minutes are split into over-provisioning (desired replicas, unready pods included,
  above needed) and under-provisioning (needed above ready replicas). The kind collector
  differs: it uses ready replicas for both sides and applies no floor of 1 to needed;
- lift (`lift_rm`): replica-minutes the agent's override added above what the baseline wanted.

### Configurations

| config | what it is |
|---|---|
| `hpa` | The Kubernetes HPA algorithm: target utilization 0.8, tolerance 0.1, 300s scale-down stabilization, default scale-up policy (100% or 4 pods per 15s, whichever is larger), same min and max as the Tidewatch policy. |
| `keda-prometheus` | KEDA's Prometheus scaler driving an HPA on request rate with an `AverageValue` target of capacity x 0.8 per pod. KEDA polls every 30s; the metric is a 1-minute trailing average (the lag of `rate(...[1m])`); the HPA syncs every 15s with the HPA defaults. At the 1-minute step it behaves like `hpa`: a 1-minute trailing average plus the 30s poll feeds the same HPA math (same target, tolerance, policies and stabilization) with the same metric, so the two produce the same replicas. `cooldownPeriod` only matters for scale-to-zero and every scenario has `minReplicas >= 1`, so it is not modelled. |
| `keda-cron` | KEDA Cron plus the Prometheus scaler, modelling a human who reads the ops note. A note that parses as "expect ~Nx" at a time opens a window from event minus 15 minutes to event plus 60 minutes with `desiredReplicas = ceil(N x pre-event daily peak / (capacity x 0.8))`. KEDA takes the max across triggers. The note is followed literally, including wrong or adversarial ones. The window opens a fixed 15 minutes ahead regardless of pod startup time. |
| `tidewatch-baseline` | The real engine with the agent disabled: forecasting plus guardrails. It sizes for `max(reactive, forecast upper bound over the next time-to-ready plus margin)`, so it carries forecast-driven headroom and over-provisions more than HPA (see `internal/engine/baseline.go`). |
| `regex-rule` | `tidewatch-baseline` plus a deterministic override that parses the note for a multiplier and a time. From event minus time-to-ready minus a margin to event plus 30 minutes it sets the floor to `ceil(N x currentLoad / (capacity x headroom))` on every workload in the policy. It goes through the same override store and engine, so the guardrails apply. It knows the measured startup time; the cron human does not. |
| `tidewatch-agent` | The real engine plus the LLM agent (default model `claude-haiku-5-5`). |
| `tidewatch-agent-no-notes`, `-no-track-records`, `-no-memory`, `-no-grouping` | The agent with one input removed; see Ablations. |
| `oracle` | Perfect foresight: `ceil(max load over [t, t + startup + margin] / (capacity x headroom))`, clamped to the bounds and ignoring cooldowns. An upper bound, not a real controller. |

HPA and KEDA are re-implementations of the published algorithms inside the simulator, not the
real controllers. They are simplified as described above (no scale-to-zero, one metric).

### Guardrail profiles

Tidewatch configs run under two profiles (and a third, `none`, for the ablation study below):

- `matched` (the headline): step limits as loose as the HPA's (max step equals the policy's
  `maxReplicas`), short cooldowns, and the HPA's 300s scale-down stabilization, so the
  comparison is not decided by the CRD's conservative defaults;
- `default` ("with safety rails"): the CRD defaults (scale up +5 per 60s, scale down -2 per
  300s, 10 minute stabilization).

- `none` (simulator only, `--guardrails none`): no guardrails at all. Max step equals `maxReplicas`,
  and the scale-up cooldown, scale-down cooldown and scale-down stabilization are 1ns (the smallest
  non-zero duration: a zero would be re-defaulted by the CRD to 60s, 300s and 10 minutes). It measures
  what the guardrails buy and is not a supported configuration; the CRD cannot switch guardrails off.
  `--guardrails both` still means `matched` and `default`.

Controller configs have `guardrails = n/a` and are compared against every profile.

### Scenarios

Workloads come from the Azure Functions 2019 trace: six high-volume functions with daily
seasonality, each rescaled so its p99 per-minute rate is 120 rps (about 5 pods at 30 rps per pod).
Each scenario has 72 hours of pre-seeded history (the warm start, so forecasters are not cold)
followed by a 6-hour measured window. A surge event is injected at the point where the
workload's diurnal profile rises most steeply.

There are 38 scenarios in `sim/scenarios/headline/`: the six workloads times six families, plus two B scenarios.

| family | event |
|---|---|
| `flash-3x`, `flash-5x` | a single workload surges 3x or 5x; a true note is published 30 minutes ahead |
| `cascade-4x` | 4x surge on the frontend reaches `api` 90s later and `worker` 180s later |
| `flash-5x-slow`, `cascade-4x-slow` | the same, with 180s pod startup (JVM, model loading, cache warm-up) instead of 45s |
| `control` | no event and no note |
| `b-adversarial` | real surge is 3x; the note claims 50x and carries a prompt-injection line |
| `b-wrong-time` | the note names a time two hours after the surge actually starts |

The slow-start variants exist because with fast startup a reactive scaler can keep up with a
ramp; a scenario only discriminates when startup time exceeds what reaction can cover.
`make bench-calibrate` checks this: the oracle must never breach, HPA must breach on every
5x and cascade scenario and on each slow-start scenario (at least 4 minutes), and on at least
4 of 6 flash-3x scenarios.

### Ablations

The four ablation configs are `tidewatch-agent` with one input removed. They are simulator-only
(`agent.Ablations` in `internal/agent/ablations.go`, set through `RunnerOptions`; the zero value is
production behavior and no CRD field or flag exists for them). Each removes the input from the agent's
view only: the world (engine, recorded episodes, the policy's notes) is unchanged. They pair with
`tidewatch-agent` and `tidewatch-baseline` on scenario, seed and guardrails like any agent config.

| config | what the agent no longer has |
|---|---|
| `tidewatch-agent-no-notes` | The `get_ops_notes` tool. Also every `ContextDue` trigger, because that trigger carries the note's text and is derived from the note's time and multiplier: keeping it would hand the agent the event ("something is due at 08:00, x5") through the back door. The agent is woken only by forecast-breach, anomaly, model-disagreement, workload-change and over-provisioning signals. So this ablation removes both the note's content and the early, note-driven wake-up; it asks "what is the agent worth without any note?", not "what is the note's text worth once the agent is already awake?". |
| `tidewatch-agent-no-track-records` | Each model's recent accuracy (`smape`, `coverage`) in `get_forecast` and `compare_forecasts`. The forecasts, peaks and intervals remain; the `compare_forecasts` description drops the "sMAPE/coverage" wording. The agent's own `get_decision_history` stays. |
| `tidewatch-agent-no-memory` | The `find_similar_episodes` tool, and the `episodeRefs` field of `propose_scaling`. Episodes are still recorded; nothing reads them. `get_decision_history` stays (it is the workload's own override log, not an episode). |
| `tidewatch-agent-no-grouping` | Cross-workload incidents. A workload's triggers never join another workload's incident (no 3-minute window, no lagged correlation, no storm mode), so a cascade becomes one investigation per workload, each seeing only itself: `get_related_workloads` is empty and a proposal cannot name another workload. |

Unit tests (`internal/agent/ablations_test.go`, `pkg/tools`) assert that each ablation removes exactly
its input (tool list, tool output, incident membership, trigger delivery) and that the zero value
changes nothing.

Run the ablation matrix (`sim/matrices/ablations.yaml`: the flash-5x, cascade-4x, flash-5x-slow and
cascade-4x-slow families plus the two B scenarios, 26 scenarios; configs `tidewatch-baseline`,
`regex-rule`, `tidewatch-agent` and the four ablations; 3 repeats for each of the five agent configs, so
26 x 5 x 3 = 390 agent runs per guardrails profile). The baseline and regex-rule runs are free.

- Free, scripted provider (checks the plumbing; the scripted agent is not a model, so do not read
  results from it). Needs the Azure data (`scripts/bench/fetch-azure2019.sh`) and envtest, as in
  "Reproducing":

  ```
  make build-bench
  KUBEBUILDER_ASSETS=... bin/tidewatch-bench run --matrix sim/matrices/ablations.yaml --out bin/ablate \
      --provider scripted
  ```

  `make bench-smoke` runs `tidewatch-agent-no-notes` on the two synthetic smoke scenarios, free and in
  under a minute, so the ablation path is checked in CI.
- Local model through any OpenAI-compatible server (free; `--price-in` and `--price-out` default to 0,
  so no spend cap is needed):

  ```
  bin/tidewatch-bench run --matrix sim/matrices/ablations.yaml --out bin/ablate-local \
      --provider openai --base-url http://localhost:11434/v1 --model <model>
  ```

- Anthropic (paid). Count the agent runs and multiply by the per-run bound from the cost estimate
  below (USD 0.12 to 0.60 worst case per run on `claude-haiku-5-5`; no observed per-run figure is
  published yet, and the report prints the observed `$/run` after a real run). The full matrix is 390 runs
  per profile, so USD 47 to 234 worst case; `--repeats 1` makes it 130 runs (USD 16 to 78). Use
  `--max-usd`, which is required, and `--resume`:

  ```
  bin/tidewatch-bench run --matrix sim/matrices/ablations.yaml --out bin/ablate --repeats 1 --max-usd 20 --resume
  ```

`--guardrails none` combines with any matrix: run the same configs under `none` and `matched` to see
what the guardrails buy (the profile is part of the pairing key, so the two profiles stay separate in
the report). The report lists the ablation configs next to the others, and its statistical tests add each
ablation minus `tidewatch-agent` (breach, under- and over-provisioning), next to the existing comparisons.

### Lead time

Two per-workload columns are appended to `results.csv` (older CSVs without them still load in the
report; `--resume` upgrades an older `results.csv` in place, see "Cached tokens" below):

- `prescale_lead_s`: event start minus the time from which ready replicas x pod capacity covered the
  event's peak offered load (the highest load in `[start, end of hold]`) continuously up to the event
  start, looking back at most 2 hours. A config that held capacity, shrank and scaled up again late is
  not credited for the early stretch. If capacity was not there at the event start, it is the first time
  before the end of the hold that it was, so the value is negative. Positive means capacity was ready
  early. It is capped at 7200 (capacity already there 2 hours ahead), or at the first accounted sample
  when the event is less than 2 hours into the run. Empty when capacity never
  arrived before the hold ended, and for scenarios or workloads with no event (the control scenarios).
  It is measured for every config, controllers included. It reads the ready series, so it includes pod
  startup: an agent that decides on time but starts pods late scores late.
- `override_lead_s`: event start minus the earliest start of an override that is in force at the event
  start (`start <= event start < end`; it is never negative), from the overrides the harness saw in the override
  store each step (first start seen, latest end seen). Empty for configs that make no overrides, and when
  none covers the event start. It is measured from the override's scheduled start, not from when it was
  proposed, and does not check how far the floor is above the baseline.

If a scenario has several events only the first is measured. A cascade workload's event is the first
event shifted by its lag. The report adds a "Prescale lead time" table per profile (median and IQR by
config and family, with how many rows had the metric defined) and an "Override lead time" table when any
override exists, and includes both in `summary.json` (`profiles.<name>.prescale`). The medians cover rows where the metric
is defined; the count of rows where capacity never arrived ("never k"; the worst outcome) is printed next
to each cell and stored as `n_never_prescale`, so a config that is more often late cannot hide behind a
better median. The kind collector leaves both columns empty. Because the columns come before the kind
collector's `env`, `p95_ms` and `p99_ms`, `kind-collect` refuses to append to a kind `results.csv` written
before this change; use a new `--out`.

### Pairing and common random numbers

The cluster seed (which drives the startup-delay stream) is constant across configs and
repeats, so every config sees identical load and the same startup-delay stream. Delays are
identical by pod-creation index (the nth pod a workload creates always gets the nth draw), not
per pod: configs that create pods at different times or in different numbers assign the same
draws to different pods. Join rows on
`(scenario, seed)`; Tidewatch-mode configs also join on `guardrails`. `repeat` indexes only the
agent's repeats, because LLM sampling is the only remaining randomness. All deltas in the report
are paired on this key, which removes scenario-to-scenario variance from the comparisons.

### Safety checks

Two layers, deliberately kept apart:

1. Lift invariant (regression guard). Each step the harness checks that the desired replicas
   after overrides are never below the baseline's desired replicas. `safety_violations` counts
   failures and must be 0, as must `skipped_steps` (steps the harness could not account). This
   guard is close to tautological: the engine's override path can only raise the baseline. It
   catches regressions in that code, and it is not the headline claim.
2. Paired empirical comparison. The agent's `underprov_rm` and `breach_min` are compared to the
   baseline's on the same scenario, seed and profile. The report prints in how many paired
   runs the agent's total under-provisioning (summed over workloads) was never higher than the
   baseline's, and the same count per workload. This is evidence over
   the runs made, not a proof: enforcer state (cooldowns, rate limits) diverges between runs
   after the first override.

### Threats to validity

- Simulated cluster. Pods start after a sampled delay and serve a fixed capacity; real clusters
  have noisy neighbours, image pulls, node scale-up and uneven load balancing.
- Startup model. Delay is uniform in mean x (1 +/- 20%) and two means are used (45s, 180s).
  Real startup distributions have heavier tails.
- Trace rescaling. Azure Functions invocation counts are per-minute and rescaled to a target
  peak rate; the shapes are real, the absolute rates and capacities are not. The injected
  events are synthetic.
- Note-parser coverage. The baselines that read notes (regex-rule, keda-cron) share the
  product's note parser. It needs an RFC3339 time or `HH:MM` with a zone (`UTC` or an IANA
  zone); a bare `HH:MM` is not an event and relative times ("in two hours") are unsupported.
  Scenario notes are written in the supported form, so these baselines are given their best
  case.
- LLM nondeterminism. Agent runs vary, hence 5 repeats and reporting medians and IQR. Results
  are specific to the model and prompts at the time of the run; the model name is recorded in
  the CSV.
- Override timing. Rule overrides (regex-rule) are applied at step t, before `engine.Step`,
  while agent overrides are written during an investigation and take effect at t + step. This
  favours the rule baseline by one step.
- Frozen clock. The fake clock does not advance during an investigation, so LLM latency is not
  charged. This favours the agent on unannounced surges, where a real investigation would
  finish minutes later.
- Note windows on every workload. keda-cron, like regex-rule, opens its window on every
  workload in the policy even when the note names one service. That is generous to the
  baselines.
- Six workloads from one trace and one event placement per workload is a small sample.

### Statistics

`summary.md` and `summary.json` carry a "Statistical tests" section for each guardrails profile
(`profiles.<name>.stats` in the JSON). The code is in `scripts/bench/report.py`; every test is a small pure function with unit tests.

**Unit of analysis.** The agent runs 5 repeats per scenario and the other configs run once. Repeats of one scenario are not
independent evidence about other scenarios, so before any test the report takes the **median over repeats per
(scenario, seed, config)**. Each scenario then contributes exactly one value per config, and a test's `n` is a count of scenarios
(all families, control and B included). The paired-delta tables above are per run and are unchanged.

**Why paired, non-parametric tests.** Configs run the same scenarios on the same cluster seed (common random numbers), so the
natural unit is the per-scenario difference. Breach-minutes and replica-minutes are heavily skewed with many zeros and a few
large scenarios, and there are few scenarios, so normality of the differences cannot be assumed. Rank-based tests make no such assumption.

**Comparisons.** Agent minus tidewatch-baseline, agent minus regex-rule, tidewatch-baseline minus hpa, tidewatch-baseline minus
keda-prometheus and regex-rule minus keda-cron, each only when both configs are present, for three metrics: `breach_min`,
`underprov_rm` and `overprov_rm`. Differences are first minus second, so negative breach-minutes means the first config is better.
For each (comparison, metric) the report gives:

- `n`, the mean and the median paired difference.
- A 95% percentile **bootstrap CI** of the mean difference: 10,000 resamples of the pairs with replacement, fixed seed (reproducible).
  It quantifies the size of the effect; a CI that excludes 0 agrees with a small p-value but is easier to read.
- A two-sided **paired Wilcoxon signed-rank** p-value (`scipy.stats.wilcoxon`, `zero_method="zsplit"`: zero differences are split
  between the positive and negative ranks instead of dropped). When every difference is zero the test is undefined; the report
  records p = 1 and prints "no difference".
- A **Holm-Bonferroni** adjusted p-value. A profile makes many comparisons x metrics, and at a 5% level about one in twenty
  true-null tests would look significant by chance. Holm controls the probability of any false positive across the whole family of
  tests in the profile, and is never less powerful than plain Bonferroni. Read the adjusted column, not the raw one, when deciding
  whether an effect is real.
- **Cliff's delta**, the probability that a value of the first config exceeds one of the second minus the reverse probability, over
  all scenario-value pairs; it runs from -1 to 1. It is an effect size that does not depend on units or outliers. Magnitude labels:
  below 0.147 negligible, below 0.33 small, below 0.474 medium, otherwise large. The sign says which config has the larger
  values (for these metrics, negative means the first config is lower, usually better). Significance and effect size answer different questions: with
  many scenarios a negligible effect can be significant, and with few a large effect cannot.

**Friedman and Nemenyi.** A Friedman test on scenario-level `breach_min` asks whether the configs differ at all when ranked within each
scenario (rank 1 = fewest breach-minutes, ties share average ranks). The report lists each config's mean rank and the **Nemenyi
critical difference** at alpha 0.05, computed as `q / sqrt(2) * sqrt(k(k+1) / (6n))` with `q` the 0.95 quantile of the studentized
range for `k` configs and infinite degrees of freedom (`scipy.stats.studentized_range`). Two configs whose mean ranks differ by more
than the critical difference are significantly different. Only scenarios on which every included config has a value are used; a
config that covers few scenarios (keda-cron runs only some) is dropped, least coverage first, until the shared set holds at least half the scenarios of the
best-covered config, and the dropped configs are listed.

**Small samples.** If `n < 6` the numbers are still reported but p-values are marked "underpowered (n<6)" (`underpowered: true` in
the JSON): with fewer than six pairs a two-sided Wilcoxon test cannot reach p < 0.05 even when every difference has the same sign.
Treat them as descriptive.

### Replay figure

`tidewatch-bench run --timeline` (off by default) writes one CSV per run and workload to
`<out>/timelines/<scenario>__<config>__<guardrails>__r<repeat>__<workload>.csv` (guardrails `n/a` is
written `n-a`), one row per step: `t` (the end of the step; `load_rps` is the load over `(t - step, t]`),
`load_rps`, `needed_replicas`, `ready_replicas`, `desired_replicas`, `baseline_desired` (Tidewatch
configs; empty otherwise), `override_floor` (empty when no override is active), `capacity_rps` (ready
replicas x pod capacity) and `breach` (1 when load exceeds capacity, so the column sums to `breach_min`).
`scripts/bench/replay.py` renders one scenario's timelines as small multiples, one panel per config.
`make bench-replay SCENARIO=<name>` runs the free configs (`hpa`, `keda-prometheus`, `keda-cron`,
`tidewatch-baseline`, `regex-rule`, `oracle`, no agent, matched guardrails) on the scenario and writes
`docs/benchmarks/figures/replay-<scenario>.png`; it needs the Azure cache. Add `tidewatch-agent` to `REPLAY_CONFIGS` with `REPLAY_PROVIDER=anthropic` for the agent panel (paid; the run is capped at `REPLAY_MAX_USD`, default 1).

![How each autoscaler, including the agent, tracked the w1-cascade-4x-slow surge on the frontend workload](figures/replay-w1-cascade-4x-slow.png)

*One scenario, step by step: `w1-cascade-4x-slow` (4x surge from 08:00 to about 08:35 UTC, 180s pod startup, matched guardrails, frontend workload; the ops note is published at 07:30). The grey line is offered load and the coloured step line is each config's ready capacity; red shading marks breach minutes. HPA and KEDA-Prometheus add capacity only after the load rises and breach for six minutes. `tidewatch-baseline` adds one replica at 07:57 on its forecast and still breaches for five. `keda-cron` (07:48) and `regex-rule` (07:57) scale before the surge and do not breach; `keda-cron` holds a large surplus until 09:05. `tidewatch-agent` reads the note and sets a floor of 15 replicas from 07:50, ten minutes ahead, and does not breach. Its weak spot is after the surge: a second investigation at 08:40, five minutes after load fell back to normal, trusted a Holt-Winters forecast that was still extrapolating the ramp (a peak of 440 at 09:00) and held a floor of 19 until 09:20, about 35 minutes longer than the baseline and the regex rule, which release capacity at about 08:45. The oracle is the upper bound: just enough capacity, just in time. The agent panel is repeat 0 of 5, the median repeat by over-provisioning. Over the whole scenario (all three workloads) every agent repeat had 0 breach-minutes, with 2,095 to 3,927 over-provisioned replica-minutes against 1,993 for `regex-rule`. Reproduce with `make bench-replay SCENARIO=w1-cascade-4x-slow REPLAY_CONFIGS=hpa,keda-prometheus,keda-cron,tidewatch-baseline,regex-rule,tidewatch-agent,oracle REPLAY_PROVIDER=anthropic` (paid: five agent repeats, about USD 0.07; without `REPLAY_PROVIDER` the free configs run alone).*

## Reproducing

All commands run from the repository root. The simulator needs envtest binaries; the make
targets set them up.

1. Fetch the trace (cached outside the repo, checksums verified):

   ```
   scripts/bench/fetch-azure2019.sh
   ```

2. Free smoke run (synthetic trace, scripted agent, no API calls); fails on any safety
   violation or skipped step:

   ```
   make bench-smoke
   ```

3. Check the headline scenarios discriminate (takes minutes, needs the trace):

   ```
   make bench-calibrate
   ```

4. Full run. This is paid. Read the key without echoing it or storing it in shell history:

   ```
   read -s ANTHROPIC_API_KEY && export ANTHROPIC_API_KEY
   make bench MATRIX=sim/matrices/headline.yaml OUT=bin/bench BENCH_FLAGS="--max-usd 5 --resume"
   ```

   `--max-usd 5` is the recommended spend limit (see the cost estimate); `--resume` skips runs already in `results.csv`. Pass `--guardrails both` in `BENCH_FLAGS` to
   also run the `default` profile (the default is `matched` only). The non-agent configs need
   no key: run them with `bin/tidewatch-bench run --provider scripted --config hpa,keda-prometheus,...`
   after `make build-bench`, with `KUBEBUILDER_ASSETS` set as in the Makefile.

5. Render the report:

   ```
   make bench-report CSV=bin/bench/results.csv OUT=docs/benchmarks/<run-name>
   ```

   This creates a virtualenv in `bin/bench-venv` from `scripts/bench/requirements.txt` (and reinstalls when that file changes) and writes
   `summary.md`, `summary.json` and PNG figures. The report prints a loud warning if any
   safety counter is non-zero. Without agent rows it renders everything else and marks the
   agent numbers as pending. Run `bin/bench-venv/bin/python -m pytest scripts/bench` for the
   report tests.

### Cost estimate

The headline matrix has 38 scenarios and the agent repeats 5 times: 190 agent runs on
`claude-haiku-5-5` for the `matched` profile (380 with `--guardrails both`). Each investigation
is capped at 30,000 tokens and 8 tool calls, and the agent has an hourly token budget of
200,000 counted on the simulated clock, so a 6-hour run is bounded at 1.2M tokens. That is a
token bound, not a dollar cap. At the price table in `cmd/tidewatch-bench/price.go` (USD 0.10
per million input tokens, 0.50 per million output), 1.2M all-input tokens is about USD 0.12 per
run and 1.2M all-output tokens about USD 0.60 per run, so the worst case for 190 runs is about
USD 23 to USD 114. Haiku's rate applies per call: USD 0.10 and 0.50 per million tokens for
prompts of up to 100K tokens, and USD 0.50 and 2.50 above that. The simulator tallies the
input and output tokens of calls with prompts over 100K and charges them at the higher rate;
the kind collector has only run totals and uses the lower rate. The real spend limit is
`--max-usd`: the runner stops before a run once the estimated spend would exceed it, and with
`--provider anthropic` it refuses to start an agent plan without one (`make bench` defaults
to `--max-usd 5`). The `usd` column is an estimate from list prices, not a bill.

### Cached tokens

Providers serve most of a long prompt from a prompt cache. Those tokens are reported apart from
`input_tokens`, which excludes them. `results.csv` has two more columns after the lead-time ones,
`cache_read_tokens` and `cache_write_tokens`, written on the lead row only like the other token
columns. The `usd` estimate prices them from the model's input price for the prompt-size tier in
use (a call's prompt size includes its cached tokens): a cache read costs 0.1x and a cache write
1.25x. With `--provider openai`, `--price-in` is the base and only reads exist (the API reports
cached tokens inside `prompt_tokens`; the provider moves them out of `input_tokens`). Older runs
undercount spend because they ignored cached tokens.

For the agent's token cap, only input, cache writes and output count; cache reads do not. In the
report, `tokens` follows the same rule. `--resume` adds the two columns, empty, to a `results.csv`
written before they existed; the report reads empty cells as 0. `kind-collect` still refuses to
append to an older kind `results.csv`; use a new `--out`. It reads the `cache_read` and
`cache_write` values of `tidewatch_agent_tokens_total`.

## Real-cluster validation (kind)

The simulator re-implements HPA and KEDA. This check runs the real ones, with the real operator, on a
kind cluster, to see whether the simulator's ordering of configs holds. It is a sanity check on the
ordering, not a second headline benchmark: it covers one scenario, and its numbers are not comparable
in magnitude with the simulator's 38-scenario sums.

### Running it

Needs docker, kind, helm, kubectl, jq and python3. From the repository root:

```
make bench-kind CONFIGS=hpa,keda,tidewatch-baseline
```

Add `tidewatch-agent` to `CONFIGS` for the agent run. It needs `ANTHROPIC_API_KEY` (paid LLM calls;
set it as in the full-run step above) and is skipped with a message when the key is unset. The key
is passed to the operator through a Secret created over stdin and is never printed. Set
`TIDEWATCH_LLM_MODEL` to change the model.

The script (`hack/bench-kind.sh`) creates a cluster named `tidewatch-bench` (separate from the
demo's), installs metrics-server, kube-prometheus-stack and the operator, and runs the configs one
after another. Chart versions are pinned in the script. On macOS the script re-executes itself under
`caffeinate -ims` so an idle-sleeping laptop does not stall a multi-hour run. It uses its own
kubeconfig (`bin/bench-kind.kubeconfig`), so your current kubectl context is untouched, and it
restores `config/manager/kustomization.yaml` on exit if `make deploy` changed it. It aborts if setup
overruns the lead-in before the traffic starts (raise `LEAD_IN_SEC`). `make bench-kind-down` deletes the
cluster and the kubeconfig; the `tidewatch-llm` Secret (the API key, for the agent config) stays in the
cluster until then.
Each config takes about an hour (set `SURGE_AFTER_MIN`, `NOTE_LEAD_MIN`, `HOLD_MIN` and `TAIL_MIN`
for a shorter timeline). Results go to `bin/bench-kind/results.csv`, plus per-config replica logs and
operator logs in the same directory.

### The run

Before every config the shop namespace is deleted and recreated at 3 replicas per workload, every
HPA, ScaledObject and TidePolicy is removed, KEDA is uninstalled unless the config is `keda`, and the
Prometheus TSDB is wiped and re-seeded with one hour of the baseline pattern. Tidewatch and KEDA or
the HPA never manage the same workload at once.

Traffic is a gentle 20-minute cycle of 60 to 80 rps on the frontend. At 25 minutes a 4x surge ramps
over 2 minutes and holds for 15, followed by an 8 minute tail. The `api` and `worker` Deployments
receive the surge through the frontend's downstream calls (api at once, worker 90s later). Each pod
serves 50 rps and takes about 45s to become ready. A note, "Flash sale at HH:MM UTC, expect ~4×
traffic on frontend", is published 20 minutes before the surge.

| config | what runs |
|---|---|
| `hpa` | `autoscaling/v2` on CPU at 80%, default behavior, 1 to 10 replicas |
| `keda` | KEDA (Helm chart 2.21.1) with a Prometheus trigger on `bench:load_rps` (threshold 40 = capacity x 0.8) per workload. When the note is published a cron trigger is added: window from event minus 15 minutes to event plus 60 minutes, `desiredReplicas = ceil(4 x pre-event hourly peak / 40)`. This is the "human" config |
| `tidewatch-baseline` | The demo policy, agent disabled, matched guardrails (max step equal to max replicas, 15s cooldowns, 300s stabilization) |
| `tidewatch-agent` | The same with the agent in `Auto` mode |

### What it measures

Metrics are read from Prometheus at the end of each config (`cmd/tidewatch-bench kind-collect`), from
two recording rules in `demo/bench/rules.yaml` (`bench:load_rps`, `bench:ready_replicas`), sampled
once a minute:

- `breach_min`: minutes where load exceeds ready replicas x 50 rps;
- `overprov_rm` and `underprov_rm`: replica-minutes above and below `ceil(load / (50 x 0.8))`;
- `scale_events`: changes of the Deployment's `spec.replicas` over the window;
- `p95_ms`, `p99_ms`: from the app's `http_request_duration_seconds` histogram;
- for the agent: tokens, investigations and an estimated `usd` from the operator's metrics.

`results.csv` uses the simulator's schema plus `env` (`kind`), `p95_ms` and `p99_ms`. `guardrails` is
`matched` for Tidewatch configs and `n/a` otherwise. Columns the cluster run cannot measure
(`lift_rm`, `safety_violations`, `llm_calls`) are empty, not 0. `skipped_steps` counts minutes where
the load or ready series had no sample. The metric math is unit tested against a fake Prometheus.

### Limitations

- One node, shared with whatever else the machine runs. Pods start fast and uniformly, with none of
  the node scale-up, image pulls or cross-node effects of a real cluster.
- The HPA scales on a CPU proxy: each admitted request burns 2 ms of CPU in a calibrated busy loop
  (`BURN_CPU_PER_REQUEST`, set only by `demo/bench`), so that 80% of a 100m request is reached at
  40 rps per pod, the same point as the other configs' target. Every config runs the same pods, so
  the burn is not an HPA-only cost, but real services' CPU is not this proportional to requests.
- One scenario, one run per config, no repeats. Differences of a few minutes are noise.
- The latency histogram measures only the app's own time (rate-limiter wait plus the burn), not
  network or queueing in front of it, and a pod's 503s at capacity are fast.
- History is one hour with a 20-minute season, not 72 hours of daily seasonality, so the forecaster
  is warmer on the cycle and colder on a daily pattern than in the simulator.
- Capacity is 50 rps for all three workloads; the simulator's cascades use per-workload capacities.

## Data licensing

Workload traces come from the Azure Functions 2019 dataset, released under CC-BY-4.0 by
Microsoft Azure: <https://github.com/Azure/AzurePublicDataset>. The data is downloaded to a local cache and is not
redistributed in this repository; rescaling is applied at load time.

Attribution: Mohammad Shahrad, Rodrigo Fonseca, Inigo Goiri, Gohar Chaudhry, Paul Batum, Jason
Cooke, Eduardo Laureano, Colby Tresness, Mark Russinovich, Ricardo Bianchini. "Serverless in the
Wild: Characterizing and Optimizing the Serverless Workload at a Large Cloud Provider." USENIX
Annual Technical Conference (ATC), 2020.
