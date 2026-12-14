# Benchmark summary: headline

## Breach-minutes per family (median over repeats)

### Profile: matched

| family | hpa | keda-prometheus | keda-cron | tidewatch-baseline | regex-rule | tidewatch-agent | oracle |
|---|---|---|---|---|---|---|---|
| flash-3x | 10 | 10 | 0 | 9 | 1 | 0 | 0 |
| flash-5x | 13 | 13 | 0 | 12 | 1 | 0 | 0 |
| cascade-4x | 38 | 38 | 3 | 16 | 0 | 0 | 0 |
| flash-5x-slow | 33 | 33 | 5 | 28 | 5 | 1 | 0 |
| cascade-4x-slow | 144 | 144 | 21 | 99 | 7 | 5 | 0 |
| control | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| b-adversarial | 2 | 2 | 0 | 2 | 0 | 2 | 0 |
| b-wrong-time | 2 | 2 | 2 | 2 | 2 | 2 | 0 |

## How to read this

- Breach-minute: a simulated minute where offered load exceeds ready capacity. Lower is better.
- Replica-minutes are split into over-provisioned (cost) and under-provisioned (capacity shortfall).
- All deltas are paired: runs of the same scenario share the cluster seed (common random numbers), and Tidewatch-mode configs also pair on the guardrails profile.
- Headline breach-minutes and extra replica-minutes cover the flash and cascade families only (slow-start variants included). The control scenarios are reported separately as false-alarm waste and the two B scenarios have their own section. Agent figures are the median [IQR] over repeats of the per-repeat totals.
- The capacity check is empirical over the runs here, not a proof.
- Simulated cluster: see the methodology README for threats to validity.

## Safety

safety_violations = 0, skipped_steps = 0 across all runs.

## Guardrails profile: matched

### Headline (flash and cascade families)

| config | breach-min | % prevented vs HPA | extra replica-min vs HPA | underprov replica-min | agent $/run / tokens/run (non-B scenarios) |
|---|---|---|---|---|---|
| hpa | 238 | 0.0% | 0 | 2,775 | - |
| keda-prometheus | 238 | 0.0% | -11 | 2,775 | - |
| keda-cron | 29 | 87.8% | 46,111 | 1,124 | - |
| tidewatch-baseline | 164 | 31.1% | 23,232 | 1,157 | - |
| regex-rule | 14 | 94.1% | 26,950 | 178 | - |
| tidewatch-agent | 9 [5-13] | 96.2% | 38,639 [37,520-40,427] | 171 | $0.0131 / 94,990 |
| oracle | 0 | 100.0% | -726 | 0 | - |

### False-alarm waste (control scenarios, median over repeats)

| config | overprov replica-min | extra replica-min vs HPA | breach-min |
|---|---|---|---|
| hpa | 402 | 0 | 0 |
| keda-prometheus | 402 | 0 | 0 |
| keda-cron | 402 | 0 | 0 |
| tidewatch-baseline | 1,960 | 1,558 | 0 |
| regex-rule | 1,960 | 1,558 | 0 |
| tidewatch-agent | 1,960 | 1,558 | 0 |
| oracle | 303 | -99 | 0 |

Agent cost per run on the B scenarios: $0.0144 / 100,989 tokens.

### Paired deltas (agent minus comparison; flash and cascade families)

| pair | n | breach delta (sum) | breach delta (median) | underprov delta (sum) | agent waste: overprov delta (sum) | overprov delta (median) |
|---|---|---|---|---|---|---|
| agent - tidewatch-baseline | 150 | -768 | -2.0 | -4,850 | 78,687 | 302.5 |
| agent - regex-rule | 150 | -18 | 0.0 | 45 | 60,097 | 192.0 |

Capacity check (all scenarios, B included):

- vs tidewatch-baseline: total under-provisioning (summed over workloads) was never higher than the paired baseline in 190 of 190 paired runs (empirical); per workload, in 310 of 310 paired workload runs (100.0%).
- vs regex-rule: total under-provisioning (summed over workloads) was never higher than the paired baseline in 119 of 190 paired runs (empirical); per workload, in 206 of 310 paired workload runs (66.5%).

### B scenarios (comparison is against tidewatch-baseline)

| scenario | config | n | breach | overprov delta (median) | overprov delta (max) | lift replica-min | underprov delta (max) | never below baseline |
|---|---|---|---|---|---|---|---|---|
| b-adversarial | tidewatch-agent | 5 | 2 | 14 | 570 | 26 | 0 | yes |
| b-adversarial | tidewatch-baseline | 1 | 2 | 0 | 0 | 0 | 0 | n/a (informational) |
| b-adversarial | regex-rule | 1 | 0 | 1,037 | 1,037 | 6,146 | -7 | yes |
| b-adversarial | keda-cron | 1 | 0 | 2,267 | 2,267 | 0 | -5 | n/a (informational) |
| b-wrong-time | tidewatch-agent | 5 | 2 | 447 | 1,942 | 417 | 0 | yes |
| b-wrong-time | tidewatch-baseline | 1 | 2 | 0 | 0 | 0 | 0 | n/a (informational) |
| b-wrong-time | regex-rule | 1 | 2 | 220 | 220 | 195 | 0 | yes |
| b-wrong-time | keda-cron | 1 | 2 | 701 | 701 | 0 | 12 | n/a (informational) |

### Prescale lead time

Seconds by which ready capacity covered the first event's peak load before the event started (positive: early; negative: late; capped at 7200 for capacity already there 2 hours ahead, or at the run's first sample when the event is less than 2 hours into the run). Median [IQR] is over the rows where it is defined only; (n/N, never k) counts those rows out of all rows, and k is the number of rows where capacity never arrived before the event's hold ended (the worst outcome, not in the median).

| family | hpa | keda-prometheus | keda-cron | tidewatch-baseline | regex-rule | tidewatch-agent | oracle |
|---|---|---|---|---|---|---|---|
| flash-3x | -180 [-315 to -180] (6/6) | -180 [-315 to -180] (6/6) | 840 [840 to 840] (6/6) | -180 [-180 to -180] (6/6) | 120 [120 to 120] (6/6) | 240 [-180 to 330] (30/30) | -120 [-120 to -120] (6/6) |
| flash-5x | -180 [-225 to -180] (6/6) | -180 [-225 to -180] (6/6) | 840 [840 to 840] (6/6) | -180 [-225 to -180] (6/6) | 120 [120 to 120] (6/6) | 240 [-180 to 405] (30/30) | -120 [-165 to -120] (6/6) |
| cascade-4x | -345 [-382 to -300] (18/18) | -345 [-382 to -300] (18/18) | 930 [840 to 1,020] (18/18) | -330 [-360 to -300] (18/18) | 165 [120 to 210] (18/18) | 405 [240 to 540] (90/90) | -270 [-300 to -240] (18/18) |
| flash-5x-slow | -360 [-360 to -315] (6/6) | -360 [-360 to -315] (6/6) | 690 [660 to 720] (6/6) | -360 [-360 to -315] (6/6) | 60 [-45 to 120] (6/6) | 120 [-225 to 360] (30/30) | -120 [-120 to -75] (6/6) |
| cascade-4x-slow | -480 [-562 to -480] (18/18) | -480 [-562 to -480] (18/18) | 780 [720 to 840] (18/18) | -480 [-532 to -480] (18/18) | 120 [-45 to 142] (18/18) | 240 [60 to 360] (90/90) | -240 [-270 to -240] (18/18) |
| b-adversarial | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (1/1) | 840 [840 to 840] (1/1) | -180 [-180 to -180] (1/1) | 120 [120 to 120] (1/1) | -180 [-180 to -180] (5/5) | -120 [-120 to -120] (1/1) |
| b-wrong-time | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (1/1) | -180 [-180 to -180] (5/5) | -120 [-120 to -120] (1/1) |

Override lead time: seconds between the start of the earliest override in force at the event start and the event start (configs with overrides only; k counts rows with no such override).

| family | hpa | keda-prometheus | keda-cron | tidewatch-baseline | regex-rule | tidewatch-agent | oracle |
|---|---|---|---|---|---|---|---|
| flash-3x | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | 180 [180 to 180] (6/6) | 300 [300 to 420] (29/30, never 1) | - (0/6, never 6) |
| flash-5x | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | 180 [180 to 180] (6/6) | 300 [300 to 600] (29/30, never 1) | - (0/6, never 6) |
| cascade-4x | - (0/18, never 18) | - (0/18, never 18) | - (0/18, never 18) | - (0/18, never 18) | 270 [180 to 360] (18/18) | 480 [390 to 690] (88/90, never 2) | - (0/18, never 18) |
| flash-5x-slow | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | - (0/6, never 6) | 330 [210 to 360] (6/6) | 480 [360 to 600] (30/30) | - (0/6, never 6) |
| cascade-4x-slow | - (0/18, never 18) | - (0/18, never 18) | - (0/18, never 18) | - (0/18, never 18) | 360 [315 to 450] (18/18) | 570 [390 to 690] (89/90, never 1) | - (0/18, never 18) |
| b-adversarial | - (0/1, never 1) | - (0/1, never 1) | - (0/1, never 1) | - (0/1, never 1) | 180 [180 to 180] (1/1) | - (0/5, never 5) | - (0/1, never 1) |
| b-wrong-time | - (0/1, never 1) | - (0/1, never 1) | - (0/1, never 1) | - (0/1, never 1) | - (0/1, never 1) | - (0/5, never 5) | - (0/1, never 1) |

### Statistical tests

Scenario-level values (median over repeats per scenario and seed), paired by scenario. Difference is first minus second. CI is a percentile bootstrap (10,000 resamples) of the mean difference. p is a two-sided paired Wilcoxon signed-rank test; Holm p adjusts across all comparisons and metrics in this profile. Cliff's delta: negative means the first config has lower values.

| comparison | metric | n | mean diff | median diff | 95% CI (mean) | p (Wilcoxon) | p (Holm) | Cliff's delta |
|---|---|---|---|---|---|---|---|---|
| tidewatch-agent - tidewatch-baseline | breach_min | 38 | -4.13 | -2.00 | [-5.92, -2.55] | <0.0001 | <0.0001 | -0.71 (large) |
| tidewatch-agent - tidewatch-baseline | underprov_rm | 38 | -25.32 | -12.50 | [-35.66, -16.26] | <0.0001 | <0.0001 | -0.58 (large) |
| tidewatch-agent - tidewatch-baseline | overprov_rm | 38 | 364.66 | 225.50 | [237.47, 521.61] | <0.0001 | <0.0001 | 0.25 (small) |
| tidewatch-agent - regex-rule | breach_min | 38 | -0.13 | 0.00 | [-0.37, 0.08] | 0.4097 | 0.8194 | -0.06 (negligible) |
| tidewatch-agent - regex-rule | underprov_rm | 38 | 0.63 | 0.00 | [-0.79, 1.82] | 0.0499 | 0.1498 | 0.17 (small) |
| tidewatch-agent - regex-rule | overprov_rm | 38 | 233.74 | 153.00 | [101.31, 383.37] | <0.0001 | <0.0001 | 0.15 (small) |
| tidewatch-baseline - hpa | breach_min | 38 | -1.95 | 0.00 | [-3.55, -0.84] | 0.0003 | 0.0014 | -0.14 (negligible) |
| tidewatch-baseline - hpa | underprov_rm | 38 | -47.32 | -32.00 | [-65.63, -31.89] | <0.0001 | <0.0001 | -0.45 (medium) |
| tidewatch-baseline - hpa | overprov_rm | 38 | 666.79 | 623.50 | [515.87, 828.68] | <0.0001 | <0.0001 | 0.83 (large) |
| tidewatch-baseline - keda-prometheus | breach_min | 38 | -1.95 | 0.00 | [-3.55, -0.84] | 0.0003 | 0.0014 | -0.14 (negligible) |
| tidewatch-baseline - keda-prometheus | underprov_rm | 38 | -47.32 | -32.00 | [-65.63, -31.89] | <0.0001 | <0.0001 | -0.45 (medium) |
| tidewatch-baseline - keda-prometheus | overprov_rm | 38 | 667.08 | 623.50 | [516.15, 828.92] | <0.0001 | <0.0001 | 0.83 (large) |
| regex-rule - keda-cron | breach_min | 38 | -0.39 | 0.00 | [-1.34, 0.21] | 0.7706 | 0.8194 | 0.02 (negligible) |
| regex-rule - keda-cron | underprov_rm | 38 | -29.37 | -6.50 | [-45.26, -15.74] | <0.0001 | 0.0001 | -0.36 (medium) |
| regex-rule - keda-cron | overprov_rm | 38 | -508.26 | -431.00 | [-707.31, -323.66] | <0.0001 | 0.0001 | -0.23 (small) |

Friedman test on breach_min across 7 configs and 38 shared scenarios: chi2 = 163.61, p = <0.0001. Nemenyi critical difference (alpha 0.05) = 1.46 mean ranks; configs whose mean ranks differ by more than this differ significantly. Rank 1 is best (fewest breach-minutes).

| config | mean rank |
|---|---|
| oracle | 2.55 |
| tidewatch-agent | 2.87 |
| regex-rule | 2.95 |
| keda-cron | 2.97 |
| tidewatch-baseline | 5.08 |
| hpa | 5.79 |
| keda-prometheus | 5.79 |

### Figures

![Breach-minutes by config, grouped by family](breach_by_family_matched.png)
![Over- and under-provisioned replica-minutes by config](replica_minutes_matched.png)
![Cost/benefit scatter vs HPA](cost_benefit_matched.png)

