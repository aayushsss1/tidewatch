import json
import sys
from pathlib import Path

import numpy as np
import pandas as pd
import pytest

sys.path.insert(0, str(Path(__file__).parent))
import report  # noqa: E402

CSV = Path(__file__).parent / "testdata" / "mini.csv"
F, A = "headline/w1-flash-5x", "headline/b-adversarial"


@pytest.fixture(scope="module")
def runs():
    return report.load(CSV)


def get(runs, sc, cfg, g, rep=0):
    return runs[(runs.scenario == sc) & (runs.config == cfg) & (runs.guardrails == g) & (runs.repeat == rep)].iloc[0]


def test_workload_rows_are_summed(runs):
    r = get(runs, F, "hpa", "n/a")
    assert (r.breach_min, r.overprov_rm, r.underprov_rm) == (40, 150, 15)


def test_lead_row_no_double_counting(runs):
    r = get(runs, F, "tidewatch-agent", "matched", 1)
    assert r.usd == pytest.approx(0.02) and r.tokens == 1200 and r.llm_calls == 4
    # 2 repeats x (flash 0.02 + control 0.01 + adversarial 0.01): usd lives on lead rows only
    assert runs[runs.config == "tidewatch-agent"].usd.sum() == pytest.approx(2 * 0.04)


def test_pairing(runs):
    m = report.paired(runs, "tidewatch-agent", "tidewatch-baseline", "matched")
    assert len(m) == 6  # 3 scenarios x 2 repeats, each joined to exactly one baseline run
    row = m[(m.scenario == F) & (m.repeat == 0)].iloc[0]
    assert row.d_breach_min == 10 - 30 and row.d_overprov_rm == 210 - 150 and row.d_underprov_rm == 7 - 12
    # controller configs pair under every profile
    assert len(report.paired(runs, "keda-cron", "tidewatch-baseline", "default")) == 1


def test_percentages_and_extra(runs):
    h = {r["config"]: r for r in report.headline(runs, "matched")}
    assert h["hpa"]["prevented_pct"] == 0
    assert h["tidewatch-baseline"]["prevented_pct"] == pytest.approx(100 * (40 - 30) / 40)
    assert h["regex-rule"]["prevented_pct"] == pytest.approx(100 * (40 - 15) / 40)
    assert h["regex-rule"]["extra_rm"] == 280 - 150
    a = h["tidewatch-agent"]  # per-repeat breach totals 10 and 6 -> median 8
    assert a["breach"] == 8 and a["repeats"] == 2 and a["prevented_pct"] == pytest.approx(100 * 32 / 40)
    assert a["usd_per_run"] == pytest.approx(0.015)  # event scenarios only
    assert a["b_usd_per_run"] == pytest.approx(0.01)


def test_share_underprov_le(runs):
    s = report.build(runs)["profiles"]["matched"]["paired"]["tidewatch-baseline"]["all"]
    assert s["n"] == 6 and s["share_underprov_le"] == 1.0 and s["n_underprov_le"] == 6
    assert s["n_workloads"] >= 6 and s["share_workload_underprov_le"] == 1.0
    assert report.build(runs)["profiles"]["matched"]["paired"]["regex-rule"]["all"]["n"] == 6


def test_headline_excludes_control_and_b(runs):
    h = {r["config"]: r for r in report.headline(runs, "matched")}
    assert h["hpa"]["breach"] == 40  # flash only: control (0) and the B scenarios do not count
    assert h["regex-rule"]["overprov"] == 280
    ctl = {c["config"]: c for c in report.control_section(runs, "matched")}
    assert ctl["hpa"]["overprov"] == 40 and ctl["hpa"]["extra_rm"] == 0


def test_run_key_includes_model():
    assert "model" in report.RUN_KEY


def test_b_section_flags_never_below(runs):
    b = {(x["family"], x["config"]): x for x in report.b_section(runs, "matched")}
    assert b[("b-adversarial", "tidewatch-agent")]["never_below_baseline"] is True
    assert b[("b-adversarial", "regex-rule")]["overprov_delta"] == 260
    assert b[("b-adversarial", "keda-cron")]["overprov_delta"] == 460
    assert b[("b-adversarial", "keda-cron")]["never_below_baseline"] is None


def test_safety_flags_nonzero(runs):
    assert report.safety(runs) == {"safety_violations": 0, "skipped_steps": 0}
    bad = runs.copy()
    bad.loc[0, "safety_violations"] = 1
    assert report.safety(bad)["safety_violations"] == 1


def test_no_agent_case(tmp_path):
    df = pd.read_csv(CSV, keep_default_na=False)
    df[df.config != "tidewatch-agent"].to_csv(tmp_path / "noagent.csv", index=False)
    out = tmp_path / "out"
    report.main([str(tmp_path / "noagent.csv"), "--out", str(out)])
    md = (out / "summary.md").read_text()
    assert "Agent results pending" in md and "How to read this" in md
    assert (out / "summary.json").exists() and list(out.glob("*.png"))


def test_full_report_writes_everything(tmp_path):
    report.main([str(CSV), "--out", str(tmp_path)])
    md = (tmp_path / "summary.md").read_text()
    assert "Paired deltas" in md and "WARNING" not in md
    assert md.index("Breach-minutes per family") < md.index("How to read this")
    matched = md.split("## Guardrails profile: matched", 1)[1].split("## Guardrails profile: default")[0]
    assert "\n| agent - tidewatch-baseline |" in matched and "\n| agent - regex-rule |" in matched
    assert "never higher than the paired baseline in 6 of 6 paired runs (empirical)" in matched
    assert len(list(tmp_path.glob("*.png"))) == 6  # 3 figures x 2 profiles
    pc = pd.read_csv(tmp_path / "paired_tidewatch-baseline_matched.csv")
    assert len(pc) == 6 and "d_underprov_rm" in pc.columns


# ---------- statistical tests ----------

def test_holm_hand_computed():
    # sorted 0.01, 0.03, 0.04 -> 3*0.01, 2*0.03, 1*0.04 -> monotone max -> 0.03, 0.06, 0.06
    assert report.holm([0.01, 0.04, 0.03]) == pytest.approx([0.03, 0.06, 0.06])
    assert report.holm([0.6, 0.01]) == pytest.approx([0.6, 0.02])
    assert report.holm([0.6, 0.9]) == [1.0, 1.0]  # capped at 1


def test_cliffs_delta_and_labels():
    assert report.cliffs_delta([5, 6], [1, 2]) == 1.0
    assert report.cliffs_delta([1, 2], [5, 6]) == -1.0
    assert report.cliffs_delta([1, 2, 3], [2, 2, 2]) == 0.0
    assert report.cliffs_delta([1, 3], [2]) == 0.0
    assert [report.cliffs_label(x) for x in (0.1, 0.2, 0.4, -0.5)] == ["negligible", "small", "medium", "large"]
    assert report.cliffs_label(0.147) == "small" and report.cliffs_label(0.33) == "medium"


def test_bootstrap_ci():
    d = np.array([1.0, 2.0, 3.0, 10.0])
    lo, hi = report.bootstrap_ci(d)
    rng = np.random.default_rng(report.BOOT_SEED)
    means = d[rng.integers(0, 4, size=(10_000, 4))].mean(axis=1)
    assert (lo, hi) == pytest.approx(tuple(np.percentile(means, [2.5, 97.5])))
    assert report.bootstrap_ci(d) == (lo, hi)  # fixed seed: reproducible
    assert 1.0 <= lo < d.mean() < hi <= 10.0
    assert report.bootstrap_ci([4.0, 4.0, 4.0]) == (4.0, 4.0)


def test_wilcoxon_p():
    from scipy.stats import wilcoxon
    d = [1.5, -0.5, 2.0, 3.0, 0.0, 4.0, 2.5, 1.0]
    assert report.wilcoxon_p(d) == pytest.approx(wilcoxon(d, zero_method="zsplit").pvalue)
    assert report.wilcoxon_p([0, 0, 0]) == 1.0


def test_friedman_ranks():
    from scipy.stats import friedmanchisquare
    m = np.array([[1, 2, 3], [1, 3, 2], [1, 2, 3]])
    chi2, p, ranks = report.friedman_ranks(m)
    assert ranks == pytest.approx([1.0, 7 / 3, 8 / 3])
    assert chi2 == pytest.approx(14 / 3)  # 12/(3*3*4) * (9+49+64) - 3*3*4
    assert (chi2, p) == pytest.approx(friedmanchisquare(*m.T))
    # ties get average ranks
    assert report.friedman_ranks([[1, 1, 3], [2, 2, 5]])[2] == pytest.approx([1.5, 1.5, 3.0])


def test_nemenyi_cd():
    # Demsar (2006) table: q_0.05(k=3)/sqrt(2) = 2.343; CD = that * sqrt(k(k+1)/(6n))
    assert report.nemenyi_cd(3, 10) == pytest.approx(2.343 * np.sqrt(12 / 60), abs=2e-3)
    assert report.nemenyi_cd(5, 20) == pytest.approx(2.728 * np.sqrt(30 / 120), abs=2e-3)


def test_scenario_level_aggregation_and_comparisons(runs):
    sv = report.scenario_values(runs, "matched")
    a = sv[(sv.config == "tidewatch-agent") & (sv.scenario == F)].iloc[0]
    assert a.breach_min == 8  # repeats total 10 and 6 -> median 8: repeats collapse to one value
    comps = report.stat_comparisons(runs, "matched")
    pairs = {(c["a"], c["b"]) for c in comps}
    assert pairs == {("tidewatch-agent", "tidewatch-baseline"), ("tidewatch-agent", "regex-rule"),
                     ("tidewatch-baseline", "hpa"), ("regex-rule", "keda-cron")}  # no keda-prometheus rows
    c = next(c for c in comps if (c["a"], c["b"], c["metric"]) == ("tidewatch-agent", "tidewatch-baseline", "breach_min"))
    # scenarios: flash 8 vs 30, control 0 vs 0, adversarial 2 vs 2 -> diffs -22, 0, 0
    assert c["n"] == 3 and c["mean_diff"] == pytest.approx(-22 / 3) and c["median_diff"] == 0
    assert c["underpowered"] and not c["no_difference"]
    assert all(0 <= c["p_holm"] <= 1 and c["p_holm"] >= c["p"] for c in comps)


def test_all_zero_differences():
    c = report.wilcoxon_p([0.0, 0.0])
    assert c == 1.0 and report.fmt_p(c, True, True) == "1 (no difference)"


def test_statistics_in_report(tmp_path):
    import json
    report.main([str(CSV), "--out", str(tmp_path)])
    md = (tmp_path / "summary.md").read_text()
    matched = md.split("## Guardrails profile: matched", 1)[1].split("## Guardrails profile: default")[0]
    assert "### Statistical tests" in matched and "tidewatch-agent - tidewatch-baseline" in matched
    assert "underpowered (n<6)" in matched and "Cliff's delta" in matched
    st = json.loads((tmp_path / "summary.json").read_text())["profiles"]["matched"]["stats"]
    c = st["comparisons"][0]
    for k in ("n", "mean_diff", "median_diff", "ci_lo", "ci_hi", "p", "p_holm", "cliffs_delta", "cliffs_label",
              "underpowered"):
        assert k in c
    assert st["comparisons"][0]["a"] == "tidewatch-agent"
    f = st["friedman"]
    assert f is None or {"mean_ranks", "nemenyi_cd", "chi2", "p", "n", "k"} <= set(f)


def test_friedman_section_drops_sparse_configs(runs):
    f = report.friedman_section(runs, "matched")
    assert f is not None and "keda-cron" not in f["configs"] and f["excluded"] == ["keda-cron"]
    assert f["n"] == 3 and f["k"] == 4 and f["underpowered"]
    assert sum(f["mean_ranks"].values()) == pytest.approx(f["k"] * (f["k"] + 1) / 2)


# ---------- prescale lead time ----------

def with_lead_columns(tmp_path):
    """mini.csv plus the appended lead-time columns, filled by config: hpa late and never for the
    api workload, the agent early with overrides, nothing for control scenarios."""
    df = pd.read_csv(CSV, keep_default_na=False)
    pre = {"hpa": -120.0, "tidewatch-baseline": -60.0, "regex-rule": 300.0, "tidewatch-agent": 600.0}
    ovr = {"regex-rule": 420.0, "tidewatch-agent": 900.0}
    df["prescale_lead_s"] = [("" if "control" in s else pre.get(c, "")) for s, c in zip(df.scenario, df.config)]
    df["override_lead_s"] = [("" if "control" in s else ovr.get(c, "")) for s, c in zip(df.scenario, df.config)]
    # one undefined row: the hpa api workload never got capacity before the hold ended
    df.loc[(df.config == "hpa") & (df.workload == "api"), "prescale_lead_s"] = ""
    p = tmp_path / "lead.csv"
    df.to_csv(p, index=False)
    return p


def test_old_csv_without_lead_columns_has_no_prescale_table(tmp_path):
    report.main([str(CSV), "--out", str(tmp_path)])
    assert "Prescale lead time" not in (tmp_path / "summary.md").read_text()
    res = json.loads((tmp_path / "summary.json").read_text())
    assert all(pr["prescale"] == [] for pr in res["profiles"].values())


def test_lead_time_rows_median_iqr_and_counts(tmp_path):
    runs = report.load(with_lead_columns(tmp_path))
    rows = {(r["config"], r["family"]): r for r in report.lead_time_rows(runs, "matched")}
    hpa = rows[("hpa", "flash-5x")]
    assert hpa["n_rows"] == 2 and hpa["n_prescale"] == 1  # the api row is undefined
    assert hpa["prescale_median"] == -120.0 and hpa["n_override"] == 0 and "override_median" not in hpa
    ag = rows[("tidewatch-agent", "flash-5x")]
    assert ag["prescale_median"] == 600.0 and ag["override_median"] == 900.0
    assert ag["n_rows"] == ag["n_prescale"] == ag["n_override"] and ag["prescale_iqr"] == (600.0, 600.0)
    assert not [k for k in rows if k[1] == "control"]  # control has no event, so no row
    # An odd count has a real median and quartiles: values 100, 200, 300, 400.
    wl = runs.attrs["workloads"].df
    idx = wl.index[(wl.config == "tidewatch-baseline") & (wl.family == "flash-5x") & (wl.guardrails == "matched")]
    vals = [100.0, 200.0, 300.0, 400.0][:len(idx)]
    wl.loc[idx[:len(vals)], "prescale_lead_s"] = vals
    r = next(r for r in report.lead_time_rows(runs, "matched") if (r["config"], r["family"]) == ("tidewatch-baseline", "flash-5x"))
    assert r["prescale_median"] == float(np.median(vals))
    assert r["prescale_iqr"] == (float(np.percentile(vals, 25)), float(np.percentile(vals, 75)))


def test_lead_time_table_and_json(tmp_path):
    out = tmp_path / "o"
    report.main([str(with_lead_columns(tmp_path)), "--out", str(out)])
    md = (out / "summary.md").read_text()
    matched = md.split("## Guardrails profile: matched", 1)[1].split("## Guardrails profile: default")[0]
    assert "### Prescale lead time" in matched and "Override lead time" in matched
    row = next(l for l in matched.splitlines() if l.startswith("| flash-5x |") and "(1/2, never 1)" in l)
    assert "-120" in row and "600" in row
    res = json.loads((out / "summary.json").read_text())
    p = res["profiles"]["matched"]["prescale"]
    assert {r["config"] for r in p} >= {"hpa", "tidewatch-agent"} and all("prescale_median" in r or r["n_prescale"] == 0 for r in p)
    # the rest of the report is untouched
    assert "Paired deltas" in md and "Statistical tests" in md


def test_never_count_and_ablation_pairs(tmp_path):
    runs = report.load(with_lead_columns(tmp_path))
    rows = {(r["config"], r["family"]): r for r in report.lead_time_rows(runs, "matched")}
    assert rows[("hpa", "flash-5x")]["n_never_prescale"] == 1
    assert rows[("tidewatch-agent", "flash-5x")]["n_never_prescale"] == 0
    # an ablation-only CSV still builds the agent sections without failing
    df = pd.read_csv(CSV, keep_default_na=False)
    abl = df[df.config == "tidewatch-agent"].copy()
    abl["config"] = "tidewatch-agent-no-notes"
    p = tmp_path / "abl.csv"
    pd.concat([df[df.config != "tidewatch-agent"], abl]).to_csv(p, index=False)
    res = report.build(report.load(p))
    assert res["has_agent"] is True
    pairs = {(c["a"], c["b"]) for c in res["profiles"]["matched"]["stats"]["comparisons"]}
    assert ("tidewatch-agent-no-notes", "tidewatch-agent") not in pairs  # no full agent in this CSV
    full = pd.concat([df, abl])
    full.to_csv(p, index=False)
    res = report.build(report.load(p))
    pairs = {(c["a"], c["b"]) for c in res["profiles"]["matched"]["stats"]["comparisons"]}
    assert ("tidewatch-agent-no-notes", "tidewatch-agent") in pairs


def test_cache_columns_read_and_legacy_csv_defaults_to_zero(tmp_path):
    # mini.csv has no cache columns: they load as 0.
    assert (report.load(CSV)[["cache_read_tokens", "cache_write_tokens"]] == 0).all().all()
    # A CSV with the appended columns (empty on one lead row, as after a migration).
    lines = CSV.read_text().splitlines()
    out = [lines[0] + ",cache_read_tokens,cache_write_tokens"]
    for ln in lines[1:]:
        out.append(ln + (",5000,100" if ",tidewatch-agent,matched,1," in ln and ln.endswith("true") else ",,"))
    p = tmp_path / "r.csv"
    p.write_text("\n".join(out) + "\n")
    r = get(report.load(p), F, "tidewatch-agent", "matched", 1)
    assert r.cache_read_tokens == 5000 and r.cache_write_tokens == 100
    # Cache reads are not counted in tokens; cache writes are.
    assert r.tokens == 1200 + 100
