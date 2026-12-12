#!/usr/bin/env python3
"""Replay figure: how each autoscaler tracked one scenario, from `tidewatch-bench run --timeline`.

Usage: python scripts/bench/replay.py <out>/timelines --scenario w1-cascade-4x-slow \
           [--scenario-file sim/scenarios/headline/w1-cascade-4x-slow.yaml] \
           [--workload frontend] --out docs/benchmarks/figures/replay-w1-cascade-4x-slow.png

One panel per config, shared axes. Each panel shows the offered load (grey line), the config's
ready capacity (ready replicas x pod capacity, a step line in the config's colour used by
report.py) and the breach intervals (load above capacity, shaded red). The event window and the
ops note's publish time come from the scenario file when given.

Timeline files are named <scenario>__<config>__<guardrails>__r<repeat>__<workload>.csv
(guardrails "n/a" is written "n-a"). Row t is the end of a step and load_rps the load over
(t - step, t], so a step's shading spans (t - step, t].
"""
import argparse
import re
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pandas as pd

sys.path.insert(0, str(Path(__file__).parent))
import report  # noqa: E402  (config names and colours shared with the report figures)

EPOCH = datetime(2026, 1, 1, tzinfo=timezone.utc)  # scenario.DefaultEpoch: trace offset 0
BREACH_COLOR = "#D55E00"
LOAD_COLOR = "#555555"
PAD_BEFORE, PAD_AFTER = timedelta(minutes=30), timedelta(minutes=45)
NAME_RE = re.compile(r"^(?P<scenario>.+?)__(?P<config>[^_].*?)__(?P<guardrails>[^_]+)__r(?P<repeat>\d+)__(?P<workload>.+)\.csv$")


def parse_duration(s: str) -> timedelta:
    """Parses a Go duration made of h, m and s parts, such as 104h, 30m or 1h30m."""
    parts = re.findall(r"(\d+(?:\.\d+)?)([hms])", str(s))
    if not parts or "".join(n + u for n, u in parts) != str(s):
        raise ValueError(f"unsupported duration {s!r}")
    return sum((timedelta(**{{"h": "hours", "m": "minutes", "s": "seconds"}[u]: float(n)}) for n, u in parts),
               timedelta())


def find_timelines(d: Path, scenario: str, workload: str, guardrails: str = "matched", repeat: int = 0) -> dict:
    """Maps config -> timeline path. Controller configs (guardrails n-a) are always included."""
    found = {}
    for p in sorted(Path(d).glob("*.csv")):
        m = NAME_RE.match(p.name)
        if not m or m["scenario"] != scenario or m["workload"] != workload or int(m["repeat"]) != repeat:
            continue
        if m["guardrails"] in ("n-a", guardrails):
            found[m["config"]] = p
    return found


def read_timeline(path: Path) -> pd.DataFrame:
    df = pd.read_csv(path, parse_dates=["t"])
    df["t"] = pd.to_datetime(df["t"], utc=True)
    return df


def breach_intervals(df: pd.DataFrame) -> list:
    """Merged (start, end) intervals of breach steps; a step with end t covers (t - step, t]."""
    if len(df) < 2:
        step = pd.Timedelta(minutes=1)
    else:
        step = df["t"].diff().dropna().min()
    out = []
    for t, b in zip(df["t"], df["breach"]):
        if not b:
            continue
        s, e = t - step, t
        if out and out[-1][1] == s:
            out[-1] = (out[-1][0], e)
        else:
            out.append((s, e))
    return out


def scenario_info(path, workload=None) -> dict:
    """Lead workload, event window and note publish time from a scenario YAML (or {})."""
    if not path:
        return {}
    import yaml
    y = yaml.safe_load(Path(path).read_text())
    info = {"lead": y["workloads"][0]["name"], "start_offset": parse_duration(y["start"]), "events": [], "notes": []}
    lag = timedelta()
    for w in y["workloads"]:
        if w["name"] == (workload or info["lead"]) and w["name"] != info["lead"]:
            lag = parse_duration(w.get("lag", "0s"))
    for e in y.get("events", []):
        s = parse_duration(e["start"]) + lag
        info["events"].append((s, s + parse_duration(e.get("ramp", "0s")) + parse_duration(e.get("hold", "0s"))))
    for n in y.get("notes", []):
        info["notes"].append(parse_duration(n["publishAt"]))
    return info


def render(timelines: dict, out: Path, title: str, info: dict = None, workload: str = "", full: bool = False):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.dates as mdates
    import matplotlib.patheffects as pe
    import matplotlib.pyplot as plt
    from matplotlib.lines import Line2D
    from matplotlib.patches import Patch

    info = info or {}
    order = [c for c in report.CONFIGS if c in timelines] + sorted(c for c in timelines if c not in report.CONFIGS)
    if not order:
        raise SystemExit("replay: no timelines to plot")
    dfs = {c: read_timeline(timelines[c]) for c in order}
    first = dfs[order[0]]
    step = first["t"].diff().dropna().min() if len(first) > 1 else pd.Timedelta(minutes=1)
    # Anchor trace offsets to wall-clock time through the first row: t0 = start of the first step.
    origin = first["t"].iloc[0] - step - info["start_offset"] if info else None
    at = (lambda off: origin + off) if info else None
    events = [(at(s), at(e)) for s, e in info.get("events", [])] if info else []
    notes = [at(n) for n in info.get("notes", [])] if info else []

    lo, hi = first["t"].iloc[0] - step, first["t"].iloc[-1]
    if not full and (events or notes):
        lo = max(lo, min(events[0][0] if events else notes[0], notes[0] if notes else events[0][0]) - PAD_BEFORE)
        hi = min(hi, (events[-1][1] if events else notes[-1]) + PAD_AFTER)
    ymax = max(max(d["load_rps"].max(), d["capacity_rps"].max()) for d in dfs.values()) * 1.08

    n = len(order)
    fig, axes = plt.subplots(n, 1, figsize=(10, 1.9 * n + 1.6), sharex=True, sharey=True, squeeze=False)
    for ax, cfg in zip(axes[:, 0], order):
        d = dfs[cfg]
        color = report.COLORS.get(cfg, "#444444")
        for s, e in breach_intervals(d):
            ax.axvspan(s, e, color=BREACH_COLOR, alpha=0.28, lw=0, zorder=1)
        for s, e in events:
            ax.axvspan(s, e, color="#999999", alpha=0.14, lw=0, zorder=0)
        for t in notes:
            ax.axvline(t, color="#333333", ls=":", lw=1.2, zorder=2)
        ax.step(d["t"], d["capacity_rps"], where="pre", color=color, lw=2.2, zorder=4,
                path_effects=[pe.Stroke(linewidth=3.4, foreground="#222222", alpha=0.3), pe.Normal()])
        ax.plot(d["t"], d["load_rps"], color=LOAD_COLOR, lw=1.5, zorder=3)
        ax.set_xlim(lo, hi)
        ax.set_ylim(0, ymax)
        mins = float(d["breach"].sum()) * step.total_seconds() / 60
        ax.set_title(f"{cfg}   ({mins:g} breach-min on {workload})", loc="left", fontsize=10, fontweight="bold", pad=3)
        ax.grid(axis="y", color="#dddddd", lw=0.6)
        ax.spines[["top", "right"]].set_visible(False)
    axes[n // 2, 0].set_ylabel("requests per second", fontsize=10)
    axes[-1, 0].xaxis.set_major_formatter(mdates.DateFormatter("%H:%M"))
    axes[-1, 0].xaxis.set_major_locator(mdates.MinuteLocator(byminute=range(0, 60, 15)))
    axes[-1, 0].set_xlabel("time (UTC)", fontsize=10)

    handles = [Line2D([], [], color=LOAD_COLOR, lw=1.5, label="offered load"),
               Line2D([], [], color="#888888", lw=2.2, label="ready capacity (colour = config)"),
               Patch(color=BREACH_COLOR, alpha=0.28, label="breach: load above capacity")]
    if events:
        handles.append(Patch(color="#999999", alpha=0.3, label="event window"))
    if notes:
        handles.append(Line2D([], [], color="#333333", ls=":", lw=1.2, label="ops note published"))
    fig.legend(handles=handles, loc="upper center", ncol=len(handles), fontsize=9, frameon=False,
               bbox_to_anchor=(0.5, 1 - 0.34 / fig.get_figheight()))
    fig.suptitle(title, fontsize=12, fontweight="bold", y=1 - 0.05 / fig.get_figheight())
    if notes and events:
        lead = (events[0][0] - notes[0]).total_seconds() / 60
        txt = (f"Ops note published at {notes[0]:%H:%M} UTC, {lead:g} min before the event starts at "
               f"{events[0][0]:%H:%M}. Workload: {workload}.")
        fig.text(0.01, 0.005, txt, fontsize=8.5, color="#333333", va="bottom")
    fig.tight_layout(rect=(0, 0.02, 1, 1 - 0.55 / fig.get_figheight()))
    out = Path(out)
    out.parent.mkdir(parents=True, exist_ok=True)
    fig.savefig(out, dpi=130)
    plt.close(fig)
    return out


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("timelines", help="the <out>/timelines directory")
    ap.add_argument("--scenario", required=True, help="scenario name (the first part of the file names)")
    ap.add_argument("--scenario-file", help="scenario YAML: lead workload, event window, note publish time")
    ap.add_argument("--workload", help="workload to plot (default: the scenario's lead workload)")
    ap.add_argument("--guardrails", default="matched", help="profile of the Tidewatch configs")
    ap.add_argument("--repeat", type=int, default=0)
    ap.add_argument("--full", action="store_true", help="plot the whole run instead of the window around the event")
    ap.add_argument("--out", required=True, help="output PNG")
    a = ap.parse_args(argv)
    wl = a.workload or (scenario_info(a.scenario_file).get("lead") if a.scenario_file else None)
    if not wl:
        ap.error("--workload is required without --scenario-file")
    tl = find_timelines(Path(a.timelines), a.scenario, wl, a.guardrails, a.repeat)
    if not tl:
        ap.error(f"no timelines for scenario {a.scenario!r} workload {wl!r} in {a.timelines}")
    info = scenario_info(a.scenario_file, wl)
    title = f"{a.scenario}: how each autoscaler tracked the surge ({wl}, {a.guardrails} guardrails)"
    render(tl, Path(a.out), title, info, wl, a.full)
    print(f"wrote {a.out} ({len(tl)} configs)")


if __name__ == "__main__":
    main()
