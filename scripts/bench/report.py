#!/usr/bin/env python3
"""Benchmark report generator for tidewatch-bench results.csv.

Usage: python scripts/bench/report.py <results.csv> --out docs/benchmarks/<run-name>/

Row model (see cmd/tidewatch-bench/run.go): one CSV row per (run x workload). A run is
(scenario, config, guardrails, repeat, seed). Per-workload columns are summed over a run's rows;
run-level columns (usd, tokens, ...) are read from the lead row only, so they are never double
counted. Pairing joins on (scenario, seed); Tidewatch-mode configs also join on guardrails,
controller configs (guardrails "n/a") pair against every profile.
"""
import argparse
import json
import re
import sys
from pathlib import Path

import numpy as np
import pandas as pd

HPA, KEDA_P, KEDA_C = "hpa", "keda-prometheus", "keda-cron"
BASE, REGEX, AGENT, ORACLE = "tidewatch-baseline", "regex-rule", "tidewatch-agent", "oracle"
# Agent ablations (the agent with one input removed); they appear only when the CSV has them.
ABLATIONS = ["tidewatch-agent-no-notes", "tidewatch-agent-no-track-records", "tidewatch-agent-no-memory",
             "tidewatch-agent-no-grouping"]
AGENT_CONFIGS = [AGENT] + ABLATIONS
CONFIGS = [HPA, KEDA_P, KEDA_C, BASE, REGEX] + AGENT_CONFIGS + [ORACLE]
TW_CONFIGS = {BASE, REGEX} | set(AGENT_CONFIGS)
FAMILIES = ["flash-3x", "flash-5x", "cascade-4x", "flash-5x-slow", "cascade-4x-slow", "control"]
B_FAMILIES = ["b-adversarial", "b-wrong-time"]
SUM_COLS = ["breach_min", "overprov_rm", "underprov_rm", "scale_events", "lift_rm",
            "safety_violations", "skipped_steps"]
LEAD_COLS = ["investigations", "llm_calls", "input_tokens", "output_tokens", "usd", "wall_seconds"]
LEAD_TIME_COLS = ["prescale_lead_s", "override_lead_s"]
# Appended after the lead-time columns; older CSVs lack them and empty cells count as 0.
CACHE_COLS = ["cache_read_tokens", "cache_write_tokens"]
RUN_KEY = ["scenario", "config", "guardrails", "repeat", "seed", "model"]
# Okabe-Ito, colorblind safe.
COLORS = {HPA: "#000000", KEDA_P: "#E69F00", KEDA_C: "#56B4E9", BASE: "#009E73",
          REGEX: "#F0E442", AGENT: "#D55E00", ORACLE: "#0072B2",
          ABLATIONS[0]: "#CC79A7", ABLATIONS[1]: "#999999", ABLATIONS[2]: "#7F3C8D", ABLATIONS[3]: "#117733"}


class _Holder:
    """Carries a DataFrame in DataFrame.attrs (pandas compares attrs with ==, which a frame breaks)."""

    def __init__(self, df):
        self.df = df


def family(scenario: str) -> str:
    name = scenario.split("/")[-1]
    return re.sub(r"^w\d+-", "", name)


def load(path) -> pd.DataFrame:
    """Reads results.csv and returns one row per run."""
    df = pd.read_csv(path, keep_default_na=False)
    df["lead"] = df["lead"].astype(str).str.lower().eq("true")
    for c in CACHE_COLS:
        df[c] = pd.to_numeric(df[c], errors="coerce").fillna(0) if c in df.columns else 0
    sums = df.groupby(RUN_KEY, as_index=False)[SUM_COLS].sum()
    lead = df[df["lead"]][RUN_KEY + LEAD_COLS + CACHE_COLS]
    if lead.duplicated(RUN_KEY).any():
        raise ValueError("more than one lead row for a run")
    runs = sums.merge(lead, on=RUN_KEY, how="left").fillna({c: 0 for c in LEAD_COLS + CACHE_COLS})
    runs["family"] = runs["scenario"].map(family)
    # Per-workload rows, kept for the per-workload capacity check.
    df["family"] = df["scenario"].map(family)
    # Lead-time columns were appended later; older CSVs lack them (and empty cells mean undefined).
    for c in LEAD_TIME_COLS:
        df[c] = pd.to_numeric(df[c], errors="coerce") if c in df.columns else np.nan
    runs.attrs["workloads"] = _Holder(df[RUN_KEY + ["workload", "family", "underprov_rm"] + LEAD_TIME_COLS])
    # Tokens that count against the agent's cap: input, cache writes and output (not cache reads).
    runs["tokens"] = runs["input_tokens"] + runs["cache_write_tokens"] + runs["output_tokens"]
    return runs


def profiles(runs: pd.DataFrame) -> list:
    p = sorted(g for g in runs["guardrails"].unique() if g != "n/a")
    return sorted(p, key=lambda g: (g != "matched", g))


def view(runs: pd.DataFrame, profile: str) -> pd.DataFrame:
    """Runs visible under a guardrails profile: its Tidewatch configs plus the controllers."""
    return runs[(runs["guardrails"] == profile) | (runs["guardrails"] == "n/a")]


def paired(runs: pd.DataFrame, a: str, b: str, profile: str) -> pd.DataFrame:
    """Per-run deltas a - b, joined on (scenario, seed) [+ guardrails for Tidewatch configs].

    Config a's repeats each pair with config b's single run. Columns are suffixed _a/_b, plus d_<col>.
    """
    v = view(runs, profile)
    ra, rb = v[v["config"] == a], v[v["config"] == b]
    cols = ["breach_min", "overprov_rm", "underprov_rm", "lift_rm"]
    m = ra[["scenario", "seed", "repeat", "family"] + cols].merge(
        rb[["scenario", "seed"] + cols], on=["scenario", "seed"], suffixes=("_a", "_b"))
    for c in cols:
        m["d_" + c] = m[c + "_a"] - m[c + "_b"]
    return m


def is_b(df):
    return df["family"].isin(B_FAMILIES)


def is_headline(df):
    """Headline scope: the flash and cascade families (control and the B scenarios excluded)."""
    return df["family"].str.startswith(("flash", "cascade"))


def is_control(df):
    return df["family"] == "control"


def iqr(x):
    x = np.asarray(x, dtype=float)
    return float(np.percentile(x, 25)), float(np.percentile(x, 75))


def per_repeat_totals(v: pd.DataFrame, config: str) -> pd.DataFrame:
    """Per-repeat totals of one config over the headline (flash and cascade) scenarios."""
    r = v[(v["config"] == config) & is_headline(v)]
    return r.groupby("repeat")[["breach_min", "overprov_rm", "underprov_rm", "usd", "tokens"]].sum()


def pct_prevented(hpa_breach, breach):
    return None if not hpa_breach else 100.0 * (hpa_breach - breach) / hpa_breach


def headline(runs: pd.DataFrame, profile: str) -> list:
    v = view(runs, profile)
    hpa = per_repeat_totals(v, HPA)
    hb, ho = (hpa["breach_min"].sum(), hpa["overprov_rm"].sum()) if len(hpa) else (0, 0)
    rows = []
    for cfg in CONFIGS:
        t = per_repeat_totals(v, cfg)
        if t.empty:
            continue
        row = {"config": cfg, "repeats": int(len(t))}
        for col, key in (("breach_min", "breach"), ("overprov_rm", "overprov"), ("underprov_rm", "underprov")):
            row[key] = float(t[col].median())
            if len(t) > 1:
                row[key + "_iqr"] = iqr(t[col])
        row["prevented_pct"] = pct_prevented(hb, row["breach"])
        row["extra_rm"] = row["overprov"] - ho
        if len(t) > 1:
            row["prevented_pct_iqr"] = tuple(pct_prevented(hb, x) if hb else None
                                             for x in (row["breach_iqr"][1], row["breach_iqr"][0]))
            row["extra_rm_iqr"] = tuple(x - ho for x in row["overprov_iqr"])
        if cfg in AGENT_CONFIGS:
            ev = v[(v["config"] == cfg) & ~is_b(v)]  # cost covers every non-B scenario, control included
            bb = v[(v["config"] == cfg) & is_b(v)]
            row["usd_per_run"], row["tokens_per_run"] = float(ev["usd"].mean()), float(ev["tokens"].mean())
            if len(bb):
                row["b_usd_per_run"], row["b_tokens_per_run"] = float(bb["usd"].mean()), float(bb["tokens"].mean())
        rows.append(row)
    return rows


def paired_workloads(runs: pd.DataFrame, a: str, b: str, profile: str) -> pd.DataFrame:
    """Per-workload underprov deltas a - b, joined like paired() plus the workload."""
    wl = runs.attrs["workloads"].df
    v = wl[(wl["guardrails"] == profile) | (wl["guardrails"] == "n/a")]
    cols = ["scenario", "seed", "workload"]
    m = v[v["config"] == a][cols + ["repeat", "underprov_rm"]].merge(
        v[v["config"] == b][cols + ["underprov_rm"]], on=cols, suffixes=("_a", "_b"))
    m["d_underprov_rm"] = m["underprov_rm_a"] - m["underprov_rm_b"]
    return m


def control_section(runs: pd.DataFrame, profile: str) -> list:
    """False-alarm waste: per-config totals over the control scenarios (no real surge)."""
    v = view(runs, profile)
    v = v[is_control(v)]
    if v.empty:
        return []
    t = v.groupby(["config", "repeat"])[["overprov_rm", "breach_min"]].sum().groupby("config").median()
    ho = float(t.loc[HPA, "overprov_rm"]) if HPA in t.index else 0.0
    return [{"config": c, "overprov": float(t.loc[c, "overprov_rm"]), "extra_rm": float(t.loc[c, "overprov_rm"]) - ho,
             "breach": float(t.loc[c, "breach_min"])} for c in CONFIGS if c in t.index]


def pair_stats(m: pd.DataFrame, w: pd.DataFrame = None) -> dict:
    if m.empty:
        return {"n": 0}
    out = {"n": int(len(m)),
            "breach_delta_sum": float(m["d_breach_min"].sum()),
            "breach_delta_median": float(m["d_breach_min"].median()),
            "underprov_delta_sum": float(m["d_underprov_rm"].sum()),
            "overprov_delta_sum": float(m["d_overprov_rm"].sum()),
            "overprov_delta_median": float(m["d_overprov_rm"].median()),
            "n_underprov_le": int((m["d_underprov_rm"] <= 0).sum()),
            "share_underprov_le": float((m["d_underprov_rm"] <= 0).mean())}
    if w is not None and len(w):
        out.update({"n_workloads": int(len(w)), "n_workload_underprov_le": int((w["d_underprov_rm"] <= 0).sum()),
                    "share_workload_underprov_le": float((w["d_underprov_rm"] <= 0).mean())})
    return out


def per_family(runs: pd.DataFrame, profile: str) -> pd.DataFrame:
    v = view(runs, profile)
    v = v[v["family"].isin(FAMILIES + B_FAMILIES)]
    g = v.groupby(["family", "config", "repeat"])["breach_min"].sum().reset_index()
    g = g.groupby(["family", "config"])["breach_min"].median().unstack("config")
    fams = [f for f in FAMILIES + B_FAMILIES if f in g.index]
    return g.reindex(index=fams, columns=[c for c in CONFIGS if c in g.columns])


def b_section(runs: pd.DataFrame, profile: str) -> list:
    out = []
    for fam in B_FAMILIES:
        for cfg in [AGENT, BASE, REGEX, KEDA_C]:
            m = paired(runs[runs["family"] == fam], cfg, BASE, profile)
            if m.empty:
                continue
            out.append({"family": fam, "config": cfg, "n": int(len(m)),
                        "breach": float(m["breach_min_a"].median()),
                        "overprov_delta": float(m["d_overprov_rm"].median()),
                        "overprov_delta_max": float(m["d_overprov_rm"].max()),
                        "lift_rm": float(m["lift_rm_a"].median()),
                        "underprov_delta_max": float(m["d_underprov_rm"].max()),
                        # Only the lift configs can only add capacity; keda-cron is informational.
                        "never_below_baseline": (bool((m["d_underprov_rm"] <= 0).all())
                                                 if cfg in (AGENT, REGEX) else None)})
    return out


def lead_time_rows(runs: pd.DataFrame, profile: str) -> list:
    """Median and IQR of prescale_lead_s and override_lead_s (seconds) by config and family.

    One value per (run x workload) row that has the metric defined, repeats included. n is the
    number of rows with a value and n_rows the number of rows (an undefined value means capacity
    never arrived before the event's hold ended, or no override covered the event). Empty when the
    CSV has no lead-time columns or no event rows.
    """
    wl = runs.attrs["workloads"].df
    wl = wl[(wl["guardrails"] == profile) | (wl["guardrails"] == "n/a")]
    if wl["prescale_lead_s"].isna().all() and wl["override_lead_s"].isna().all():
        return []
    out = []
    fams = FAMILIES + B_FAMILIES
    fams += sorted(set(wl["family"]) - set(fams))  # other scenario sets (smoke, custom)
    for cfg in CONFIGS:
        for fam in fams:
            g = wl[(wl["config"] == cfg) & (wl["family"] == fam)]
            if g.empty or (g["prescale_lead_s"].isna().all() and g["override_lead_s"].isna().all()
                           and fam == "control"):
                continue
            row = {"config": cfg, "family": fam, "n_rows": int(len(g))}
            for col, key in (("prescale_lead_s", "prescale"), ("override_lead_s", "override")):
                x = g[col].dropna().to_numpy(dtype=float)
                row["n_" + key] = int(len(x))
                row["n_never_" + key] = int(len(g) - len(x))  # rows where it is undefined
                if len(x):
                    row[key + "_median"] = float(np.median(x))
                    row[key + "_iqr"] = iqr(x)
            out.append(row)
    return out


def safety(runs: pd.DataFrame) -> dict:
    return {"safety_violations": int(runs["safety_violations"].sum()),
            "skipped_steps": int(runs["skipped_steps"].sum())}


# ---------- statistical tests ----------

STAT_METRICS = ["breach_min", "underprov_rm", "overprov_rm"]
BOOT_RESAMPLES, BOOT_SEED, MIN_POWERED_N = 10_000, 20240601, 6
# (a, b): a - b. The first two are the agent comparisons the report already makes.
STAT_PAIRS = [(AGENT, BASE), (AGENT, REGEX), (BASE, HPA), (BASE, KEDA_P), (REGEX, KEDA_C)] + [
    (a, AGENT) for a in ABLATIONS]  # ablation minus the full agent: what removing an input costs


def bootstrap_ci(d, n_resamples=BOOT_RESAMPLES, seed=BOOT_SEED, alpha=0.05):
    """Percentile bootstrap CI of the mean of d (resampling pairs with replacement)."""
    d = np.asarray(d, dtype=float)
    rng = np.random.default_rng(seed)
    means = d[rng.integers(0, len(d), size=(n_resamples, len(d)))].mean(axis=1)
    lo, hi = np.percentile(means, [100 * alpha / 2, 100 * (1 - alpha / 2)])
    return float(lo), float(hi)


def cliffs_delta(x, y):
    """P(x > y) - P(x < y) over all (x_i, y_j) pairs, in [-1, 1]."""
    x, y = np.asarray(x, dtype=float), np.asarray(y, dtype=float)
    gt = (x[:, None] > y[None, :]).sum()
    lt = (x[:, None] < y[None, :]).sum()
    return float(gt - lt) / (len(x) * len(y))


def cliffs_label(delta):
    a = abs(delta)
    return "negligible" if a < 0.147 else "small" if a < 0.33 else "medium" if a < 0.474 else "large"


def holm(pvals):
    """Holm-Bonferroni adjusted p-values (step-down, monotone, capped at 1), in input order."""
    p = np.asarray(pvals, dtype=float)
    order = np.argsort(p)
    adj = np.empty(len(p))
    running = 0.0
    for rank, i in enumerate(order):
        running = max(running, (len(p) - rank) * p[i])
        adj[i] = min(running, 1.0)
    return [float(x) for x in adj]


def wilcoxon_p(d):
    """Two-sided paired Wilcoxon signed-rank p (zsplit zeros). All-zero differences give p=1."""
    from scipy.stats import wilcoxon
    d = np.asarray(d, dtype=float)
    if not np.any(d != 0):
        return 1.0
    return float(wilcoxon(d, zero_method="zsplit", alternative="two-sided").pvalue)


def friedman_ranks(matrix):
    """Friedman test on an (n blocks x k treatments) matrix; lower value = better = rank 1.

    Returns (chi2, p, mean_ranks); ties get average ranks.
    """
    from scipy.stats import friedmanchisquare, rankdata
    m = np.asarray(matrix, dtype=float)
    ranks = np.apply_along_axis(rankdata, 1, m)
    chi2, p = friedmanchisquare(*m.T)
    return float(chi2), float(p), [float(r) for r in ranks.mean(axis=0)]


def nemenyi_cd(k, n, alpha=0.05):
    """Nemenyi critical difference of mean ranks: q_alpha(k, inf) / sqrt(2) * sqrt(k(k+1) / (6n))."""
    from scipy.stats import studentized_range
    q = studentized_range.ppf(1 - alpha, k, np.inf)
    return float(q / np.sqrt(2) * np.sqrt(k * (k + 1) / (6.0 * n)))


def scenario_values(runs: pd.DataFrame, profile: str) -> pd.DataFrame:
    """Median over repeats per (scenario, seed, config): one value per scenario, so repeats of the
    agent are not counted as independent pairs."""
    v = view(runs, profile)
    return v.groupby(["scenario", "seed", "config"])[STAT_METRICS].median().reset_index()


def stat_comparisons(runs: pd.DataFrame, profile: str) -> list:
    sv = scenario_values(runs, profile)
    present = set(sv["config"])
    out = []
    for a, b in STAT_PAIRS:
        if a not in present or b not in present:
            continue
        m = sv[sv["config"] == a].merge(sv[sv["config"] == b], on=["scenario", "seed"], suffixes=("_a", "_b"))
        if m.empty:
            continue
        for met in STAT_METRICS:
            x, y = m[met + "_a"].to_numpy(), m[met + "_b"].to_numpy()
            d = x - y
            lo, hi = bootstrap_ci(d)
            cd = cliffs_delta(x, y)
            out.append({"a": a, "b": b, "metric": met, "n": int(len(d)),
                        "mean_diff": float(d.mean()), "median_diff": float(np.median(d)),
                        "ci_lo": lo, "ci_hi": hi, "p": wilcoxon_p(d), "no_difference": bool(not np.any(d != 0)),
                        "cliffs_delta": cd, "cliffs_label": cliffs_label(cd),
                        "underpowered": bool(len(d) < MIN_POWERED_N)})
    for c, padj in zip(out, holm([c["p"] for c in out])):
        c["p_holm"] = padj
    return out


def friedman_section(runs: pd.DataFrame, profile: str):
    """Friedman test on scenario-level breach_min across configs sharing the same scenarios.

    Configs covering few scenarios (keda-cron runs only some) are dropped, least coverage first, until
    the shared scenario set holds at least half the scenarios of the best-covered config.
    """
    sv = scenario_values(runs, profile)
    wide = sv.pivot(index=["scenario", "seed"], columns="config", values="breach_min")
    cfgs = [c for c in CONFIGS if c in wide.columns]
    target = max(wide[c].notna().sum() for c in cfgs) / 2 if cfgs else 0
    dropped = []
    while len(cfgs) >= 3:
        common = wide[cfgs].dropna()
        if len(common) >= max(target, 2):
            break
        worst = min(cfgs, key=lambda c: wide[c].notna().sum())
        cfgs.remove(worst)
        dropped.append(worst)
    if len(cfgs) < 3:
        return None
    common = wide[cfgs].dropna()
    if len(common) < 2:
        return None
    chi2, p, ranks = friedman_ranks(common.to_numpy())
    return {"configs": cfgs, "excluded": [c for c in CONFIGS if c in wide.columns and c not in cfgs],
            "n": int(len(common)), "k": len(cfgs), "chi2": chi2, "p": p,
            "mean_ranks": dict(zip(cfgs, ranks)), "nemenyi_cd": nemenyi_cd(len(cfgs), len(common)),
            "underpowered": bool(len(common) < MIN_POWERED_N)}


def stats_section(runs: pd.DataFrame, profile: str) -> dict:
    return {"comparisons": stat_comparisons(runs, profile), "friedman": friedman_section(runs, profile)}


def build(runs: pd.DataFrame) -> dict:
    has_agent = bool(runs["config"].isin(AGENT_CONFIGS).any())
    has_full = bool((runs["config"] == AGENT).any())
    res = {"has_agent": has_agent, "safety": safety(runs), "profiles": {}}
    for p in profiles(runs):
        pr = {"headline": headline(runs, p), "control": control_section(runs, p), "b": b_section(runs, p),
              "paired": {}, "stats": stats_section(runs, p), "prescale": lead_time_rows(runs, p)}
        if has_full:
            for other in (BASE, REGEX):
                m = paired(runs, AGENT, other, p)
                w = paired_workloads(runs, AGENT, other, p)
                pr["paired"][other] = {"events": pair_stats(m[is_headline(m)]), "all": pair_stats(m, w)}
        res["profiles"][p] = pr
    return res


# ---------- figures ----------

def figures(runs: pd.DataFrame, profile: str, out: Path) -> list:
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams.update({"font.size": 11, "axes.spines.top": False, "axes.spines.right": False})
    v = view(runs, profile)
    files = []

    # 1. breach-minutes by config, grouped by family
    tab = per_family(runs, profile)
    fig, ax = plt.subplots(figsize=(11, 5))
    w = 0.8 / max(len(tab.columns), 1)
    for i, cfg in enumerate(tab.columns):
        ax.bar(np.arange(len(tab)) + i * w, tab[cfg].values, w, label=cfg, color=COLORS[cfg])
    ax.set_xticks(np.arange(len(tab)) + 0.4 - w / 2)
    ax.set_xticklabels(tab.index, rotation=25, ha="right")
    ax.set_ylabel("breach-minutes (summed over scenarios)")
    ax.set_title(f"SLO breach-minutes by config and scenario family ({profile} guardrails)")
    ax.legend(ncol=4, fontsize=9)
    fig.tight_layout()
    f = f"breach_by_family_{profile}.png"
    fig.savefig(out / f, dpi=130)
    plt.close(fig)
    files.append((f, "Breach-minutes by config, grouped by family"))

    # 2. replica-minutes (over and under)
    hl = headline(runs, profile)
    fig, ax = plt.subplots(figsize=(9, 5))
    x = np.arange(len(hl))
    ax.bar(x - 0.2, [r["overprov"] for r in hl], 0.4, label="over-provisioned", color="#0072B2")
    ax.bar(x + 0.2, [r["underprov"] for r in hl], 0.4, label="under-provisioned", color="#D55E00")
    ax.set_xticks(x)
    ax.set_xticklabels([r["config"] for r in hl], rotation=25, ha="right")
    ax.set_ylabel("replica-minutes (flash and cascade scenarios)")
    ax.set_title(f"Replica-minutes by config ({profile} guardrails)")
    ax.legend()
    fig.tight_layout()
    f = f"replica_minutes_{profile}.png"
    fig.savefig(out / f, dpi=130)
    plt.close(fig)
    files.append((f, "Over- and under-provisioned replica-minutes by config"))

    # 3. cost/benefit scatter
    fig, ax = plt.subplots(figsize=(8, 6))
    for r in hl:
        if r["config"] == HPA or r["prevented_pct"] is None:
            continue
        xerr = yerr = None
        if "extra_rm_iqr" in r:
            lo, hi = r["extra_rm_iqr"]
            xerr = [[max(r["extra_rm"] - lo, 0)], [max(hi - r["extra_rm"], 0)]]
            ylo, yhi = r["prevented_pct_iqr"]
            if ylo is not None:
                yerr = [[max(r["prevented_pct"] - ylo, 0)], [max(yhi - r["prevented_pct"], 0)]]
        y = r["prevented_pct"]
        ax.errorbar(r["extra_rm"], y, xerr=xerr, yerr=yerr, fmt="o", ms=9,
                    color=COLORS[r["config"]], mec="black", label=r["config"], capsize=4)
    ax.axhline(0, color="grey", lw=0.8)
    ax.axvline(0, color="grey", lw=0.8)
    ax.set_xlabel("extra replica-minutes vs HPA (cost)")
    ax.set_ylabel("% breach-minutes prevented vs HPA (benefit)")
    ax.set_title(f"Cost/benefit vs HPA ({profile} guardrails)\nup and left is better; agent bars are IQR over repeats")
    ax.legend(fontsize=9)
    fig.tight_layout()
    f = f"cost_benefit_{profile}.png"
    fig.savefig(out / f, dpi=130)
    plt.close(fig)
    files.append((f, "Cost/benefit scatter vs HPA"))
    return files


# ---------- markdown ----------

def num(x, d=0):
    return "-" if x is None or (isinstance(x, float) and np.isnan(x)) else f"{x:,.{d}f}"


def span(iqr_, d=0):
    return "" if not iqr_ or None in iqr_ else f" [{num(iqr_[0], d)}-{num(iqr_[1], d)}]"


def md_table(header, rows):
    return "\n".join(["| " + " | ".join(header) + " |", "|" + "|".join("---" for _ in header) + "|"]
                     + ["| " + " | ".join(str(c) for c in r) + " |" for r in rows])


def family_table(runs: pd.DataFrame, p: str) -> list:
    tab = per_family(runs, p)
    return [md_table(["family"] + list(tab.columns), [[f] + [num(x) for x in tab.loc[f]] for f in tab.index]), ""]


def fmt_p(p, under, no_diff=False):
    if no_diff:
        return "1 (no difference)"
    t = "<0.0001" if p < 1e-4 else f"{p:.4f}"
    return t + (" (underpowered (n<6))" if under else "")


def stats_md(st: dict) -> list:
    L = ["### Statistical tests", "",
         "Scenario-level values (median over repeats per scenario and seed), paired by scenario. Difference is "
         "first minus second. CI is a percentile bootstrap (10,000 resamples) of the mean difference. p is a "
         "two-sided paired Wilcoxon signed-rank test; Holm p adjusts across all comparisons and metrics in this "
         "profile. Cliff's delta: negative means the first config has lower values.", ""]
    if not st["comparisons"]:
        L += ["No comparisons available.", ""]
    else:
        L += [md_table(["comparison", "metric", "n", "mean diff", "median diff", "95% CI (mean)", "p (Wilcoxon)",
                        "p (Holm)", "Cliff's delta"],
                       [[f"{c['a']} - {c['b']}", c["metric"], c["n"], num(c["mean_diff"], 2), num(c["median_diff"], 2),
                         f"[{num(c['ci_lo'], 2)}, {num(c['ci_hi'], 2)}]",
                         fmt_p(c["p"], c["underpowered"], c["no_difference"]),
                         fmt_p(c["p_holm"], c["underpowered"], c["no_difference"]),
                         f"{c['cliffs_delta']:.2f} ({c['cliffs_label']})"] for c in st["comparisons"]]), ""]
    f = st["friedman"]
    if f is None:
        L += ["Friedman test: not enough configs sharing the same scenarios.", ""]
    else:
        L += [f"Friedman test on breach_min across {f['k']} configs and {f['n']} shared scenarios: "
              f"chi2 = {f['chi2']:.2f}, p = {fmt_p(f['p'], f['underpowered'])}. "
              f"Nemenyi critical difference (alpha 0.05) = {f['nemenyi_cd']:.2f} mean ranks; configs whose mean "
              "ranks differ by more than this differ significantly. Rank 1 is best (fewest breach-minutes).", ""]
        if f["excluded"]:
            L += [f"Excluded for lack of shared scenarios: {', '.join(f['excluded'])}.", ""]
        L += [md_table(["config", "mean rank"], [[c, f"{r:.2f}"] for c, r in sorted(f["mean_ranks"].items(),
                                                                                    key=lambda kv: kv[1])]), ""]
    return L


def lead_time_md(rows: list) -> list:
    """The "Prescale lead time" table: family rows, config columns, cells median [IQR] (n defined/n rows)."""
    if not rows:
        return []
    cfgs = [c for c in CONFIGS if any(r["config"] == c for r in rows)]
    fams = list(dict.fromkeys(r["family"] for r in rows))
    by = {(r["config"], r["family"]): r for r in rows}

    def table(key):
        body = []
        for f in fams:
            cells = []
            for c in cfgs:
                r = by.get((c, f))
                if r is None:
                    cells.append("-")
                    continue
                never = f", never {r['n_never_' + key]}" if r["n_never_" + key] else ""
                if not r["n_" + key]:
                    cells.append(f"- (0/{r['n_rows']}{never})")
                else:
                    lo, hi = r[key + "_iqr"]
                    cells.append(f"{num(r[key + '_median'])} [{num(lo)} to {num(hi)}] "
                                 f"({r['n_' + key]}/{r['n_rows']}{never})")
            body.append([f] + cells)
        return md_table(["family"] + cfgs, body)

    L = ["### Prescale lead time", "",
         "Seconds by which ready capacity covered the first event's peak load before the event started "
         "(positive: early; negative: late; capped at 7200 for capacity already there 2 hours ahead, or at the "
         "run's first sample when the event is less than 2 hours into the run). Median [IQR] is over the rows "
         "where it is defined only; (n/N, never k) counts those rows out of all rows, and k is the number of rows "
         "where capacity never arrived before the event's hold ended (the worst outcome, not in the median).", "", table("prescale"), ""]
    if any(r["n_override"] for r in rows):
        L += ["Override lead time: seconds between the start of the earliest override in force at the event start "
              "and the event start (configs with overrides only; k counts rows with no such override).", "", table("override"), ""]
    return L


def render(runs: pd.DataFrame, res: dict, figs: dict, title: str) -> str:
    L = [f"# Benchmark summary: {title}", ""]
    L += ["## Breach-minutes per family (median over repeats)", ""]
    for p in res["profiles"]:
        L += [f"### Profile: {p}", ""] + family_table(runs, p)
    L += ["## How to read this", "",
          "- Breach-minute: a simulated minute where offered load exceeds ready capacity. Lower is better.",
          "- Replica-minutes are split into over-provisioned (cost) and under-provisioned (capacity shortfall).",
          "- All deltas are paired: runs of the same scenario share the cluster seed (common random numbers), "
          "and Tidewatch-mode configs also pair on the guardrails profile.",
          "- Headline breach-minutes and extra replica-minutes cover the flash and cascade families only "
          "(slow-start variants included). The control scenarios are reported separately as false-alarm waste "
          "and the two B scenarios have their own section. Agent figures are the median [IQR] over repeats of "
          "the per-repeat totals.",
          "- The capacity check is empirical over the runs here, not a proof.",
          "- Simulated cluster: see the methodology README for threats to validity.", ""]
    s = res["safety"]
    L += ["## Safety", ""]
    if s["safety_violations"] or s["skipped_steps"]:
        L += [f"> **WARNING: SAFETY CHECK FAILED.** safety_violations={s['safety_violations']}, "
              f"skipped_steps={s['skipped_steps']}. Both must be 0. Do not publish these results.", ""]
    else:
        L += ["safety_violations = 0, skipped_steps = 0 across all runs.", ""]
    for p, pr in res["profiles"].items():
        L += [f"## Guardrails profile: {p}", "", "### Headline (flash and cascade families)", ""]
        rows = []
        for r in pr["headline"]:
            agent = r["config"] in AGENT_CONFIGS
            rows.append([r["config"], num(r["breach"]) + (span(r.get("breach_iqr")) if agent else ""),
                         num(r["prevented_pct"], 1) + ("%" if r["prevented_pct"] is not None else ""),
                         num(r["extra_rm"]) + (span(r.get("extra_rm_iqr")) if agent else ""),
                         num(r["underprov"]),
                         f"${r['usd_per_run']:.4f} / {num(r['tokens_per_run'])}" if agent else "-"])
        L += [md_table(["config", "breach-min", "% prevented vs HPA", "extra replica-min vs HPA",
                        "underprov replica-min", "agent $/run / tokens/run (non-B scenarios)"], rows), ""]
        if pr["control"]:
            L += ["### False-alarm waste (control scenarios, median over repeats)", "",
                  md_table(["config", "overprov replica-min", "extra replica-min vs HPA", "breach-min"],
                           [[c["config"], num(c["overprov"]), num(c["extra_rm"]), num(c["breach"])]
                            for c in pr["control"]]), ""]
        if not res["has_agent"]:
            L += ["Agent results pending.", ""]
        else:
            if any("b_usd_per_run" in r for r in pr["headline"]):
                r = next(r for r in pr["headline"] if "b_usd_per_run" in r)
                L += [f"Agent cost per run on the B scenarios: ${r['b_usd_per_run']:.4f} / "
                      f"{num(r['b_tokens_per_run'])} tokens.", ""]
            L += ["### Paired deltas (agent minus comparison; flash and cascade families)", ""]
            rows, checks = [], []
            for other, d in pr["paired"].items():
                e, a = d["events"], d["all"]
                if e["n"]:
                    rows.append([f"agent - {other}", e["n"], num(e["breach_delta_sum"]), num(e["breach_delta_median"], 1),
                                 num(e["underprov_delta_sum"]), num(e["overprov_delta_sum"]),
                                 num(e["overprov_delta_median"], 1)])
                if a["n"]:
                    c = (f"- vs {other}: total under-provisioning (summed over workloads) was never higher than the "
                         f"paired baseline in {a['n_underprov_le']} of {a['n']} paired runs (empirical)")
                    if "n_workloads" in a:
                        c += (f"; per workload, in {a['n_workload_underprov_le']} of {a['n_workloads']} paired "
                              f"workload runs ({100 * a['share_workload_underprov_le']:.1f}%)")
                    checks.append(c + ".")
            L += [md_table(["pair", "n", "breach delta (sum)", "breach delta (median)", "underprov delta (sum)",
                            "agent waste: overprov delta (sum)", "overprov delta (median)"], rows), ""]
            if checks:
                L += ["Capacity check (all scenarios, B included):", ""] + checks + [""]
        L += ["### B scenarios (comparison is against tidewatch-baseline)", ""]
        if pr["b"]:
            L += [md_table(["scenario", "config", "n", "breach", "overprov delta (median)", "overprov delta (max)",
                            "lift replica-min", "underprov delta (max)", "never below baseline"],
                           [[b["family"], b["config"], b["n"], num(b["breach"]), num(b["overprov_delta"]),
                             num(b["overprov_delta_max"]), num(b["lift_rm"]), num(b["underprov_delta_max"]),
                             {True: "yes", False: "NO", None: "n/a (informational)"}[b["never_below_baseline"]]]
                            for b in pr["b"]]), ""]
        else:
            L += ["No B-scenario rows.", ""]
        L += lead_time_md(pr.get("prescale", []))
        L += stats_md(pr["stats"])
        L += ["### Figures", ""] + [f"![{cap}]({fn})" for fn, cap in figs.get(p, [])] + [""]
    return "\n".join(L)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("csv")
    ap.add_argument("--out", required=True)
    a = ap.parse_args(argv)
    runs = load(a.csv)
    out = Path(a.out)
    out.mkdir(parents=True, exist_ok=True)
    res = build(runs)
    for p in res["profiles"]:
        if (runs["config"] == AGENT).any():
            for other in (BASE, REGEX):
                paired(runs, AGENT, other, p).to_csv(out / f"paired_{other}_{p}.csv", index=False)
    figs = {p: figures(runs, p, out) for p in res["profiles"]}
    (out / "summary.md").write_text(render(runs, res, figs, out.name or "results") + "\n")
    (out / "summary.json").write_text(json.dumps(res, indent=2, default=lambda o: None if o is None else str(o)) + "\n")
    s = res["safety"]
    if s["safety_violations"] or s["skipped_steps"]:
        print(f"WARNING: SAFETY CHECK FAILED {s}", file=sys.stderr)
    print(f"wrote {out}/summary.md, summary.json and {sum(len(f) for f in figs.values())} figures")


if __name__ == "__main__":
    main()
