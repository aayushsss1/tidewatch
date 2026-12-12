import sys
from pathlib import Path

import pandas as pd

sys.path.insert(0, str(Path(__file__).parent))
import replay  # noqa: E402

HEADER = "t,load_rps,needed_replicas,ready_replicas,desired_replicas,baseline_desired,override_floor,capacity_rps,breach\n"


def write(d, config, guardrails, caps, tw=False):
    loads = [10, 10, 50, 50, 10]
    rows = []
    for i, (load, cap) in enumerate(zip(loads, caps)):
        rows.append(f"2026-01-05T05:0{i + 1}:00Z,{load},2,{cap // 10},{cap // 10},{'2' if tw else ''},,{cap},{int(load > cap)}")
    (d / f"s__{config}__{guardrails}__r0__web.csv").write_text(HEADER + "\n".join(rows) + "\n")


def fixture(tmp_path):
    write(tmp_path, "hpa", "n-a", [20, 20, 20, 20, 60])
    write(tmp_path, "oracle", "n-a", [20, 20, 60, 60, 20])
    write(tmp_path, "tidewatch-baseline", "matched", [20, 20, 20, 60, 60], tw=True)
    write(tmp_path, "tidewatch-baseline", "default", [20, 20, 20, 20, 20], tw=True)
    (tmp_path / "other__hpa__n-a__r0__web.csv").write_text("ignored")
    return tmp_path


def test_find_timelines_selects_scenario_workload_and_profile(tmp_path):
    found = replay.find_timelines(fixture(tmp_path), "s", "web")
    assert sorted(found) == ["hpa", "oracle", "tidewatch-baseline"]
    assert "matched" in found["tidewatch-baseline"].name


def test_breach_intervals_merge_consecutive_steps(tmp_path):
    df = replay.read_timeline(fixture(tmp_path) / "s__hpa__n-a__r0__web.csv")
    iv = replay.breach_intervals(df)
    assert len(iv) == 1
    assert iv[0] == (pd.Timestamp("2026-01-05T05:02:00Z"), pd.Timestamp("2026-01-05T05:04:00Z"))


def test_parse_duration():
    assert replay.parse_duration("1h30m").total_seconds() == 5400
    assert replay.parse_duration("104h").total_seconds() == 104 * 3600


def test_renders_from_tiny_fixture(tmp_path):
    d = fixture(tmp_path)
    scen = tmp_path / "s.yaml"
    scen.write_text("name: s\nstart: 101h\nworkloads:\n  - {name: web}\n"
                    "events:\n  - {kind: surge, start: 101h2m, ramp: 1m, hold: 1m, mult: 5}\n"
                    "notes:\n  - {publishAt: 101h1m, text: x}\n")
    out = tmp_path / "out" / "replay.png"
    replay.main([str(d), "--scenario", "s", "--scenario-file", str(scen), "--out", str(out)])
    assert out.read_bytes()[:8] == b"\x89PNG\r\n\x1a\n" and out.stat().st_size > 5000


def test_renders_without_scenario_file(tmp_path):
    out = tmp_path / "r.png"
    replay.main([str(fixture(tmp_path)), "--scenario", "s", "--workload", "web", "--out", str(out)])
    assert out.stat().st_size > 5000
