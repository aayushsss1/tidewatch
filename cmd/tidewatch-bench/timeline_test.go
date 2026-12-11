package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/aayushsss1/tidewatch/sim/baselines"
	"github.com/aayushsss1/tidewatch/sim/cluster"
	"github.com/aayushsss1/tidewatch/sim/harness"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

const surgeScenario = testScenario + `
events:
  - {kind: surge, start: 2h30m, ramp: 2m, hold: 10m, mult: 5}
`

func readTimeline(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestTimelineMatchesMetrics runs the real harness with a controller baseline and checks
// the timeline against the run's own metrics and the step grid.
func TestTimelineMatchesMetrics(t *testing.T) {
	sc, err := scenario.Parse([]byte(surgeScenario), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := baselines.New(cfgHPA, sc, baselines.Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Run(context.Background(), sc, 0, harness.Options{Timeline: true})
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	p := plannedRun{ScenarioID: "grp/a-flash", Config: cfgHPA, Guardrails: "n/a"}
	if err := writeTimelines(out, sc, p, res); err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, w := range sc.Workloads {
		rows := readTimeline(t, timelinePath(out, p, res.Scenario, w.Name))
		if len(rows[0]) != len(timelineHeader) {
			t.Fatalf("header %v", rows[0])
		}
		rows = rows[1:]
		if want := int(sc.Duration / sc.Step); len(rows) != want {
			t.Fatalf("%s: %d rows, want %d", w.Name, len(rows), want)
		}
		breach := 0.0
		for i, r := range rows {
			ts, err := time.Parse(time.RFC3339, r[0])
			if err != nil {
				t.Fatal(err)
			}
			if want := sc.StartTime().Add(time.Duration(i+1) * sc.Step); !ts.Equal(want) {
				t.Fatalf("%s row %d: t=%s, want %s", w.Name, i, ts, want)
			}
			if r[5] != "" || r[6] != "" {
				t.Fatalf("controller baseline has baseline_desired/override_floor: %v", r)
			}
			b, _ := strconv.Atoi(r[8])
			breach += float64(b) * sc.Step.Minutes()
		}
		if got := res.PerWorkload[w.Name].BreachMinutes; breach != got {
			t.Fatalf("%s: timeline breach %v != breach_min %v", w.Name, breach, got)
		}
		total += breach
	}
	if total == 0 {
		t.Fatal("scenario should breach under HPA, or the test checks nothing")
	}
}

func TestTimelineFlag(t *testing.T) {
	var calls []plannedRun
	rc := fakeRC(t, fixture(t, ""), &calls)
	rc.Timeline = true
	rc.Configs = []string{cfgHPA}
	base := rc.exec
	rc.exec = func(c context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error) {
		res, err := base(c, sc, p, seed)
		res.Scenario = sc.Name
		m := res.PerWorkload[leadName]
		m.Samples = []cluster.Sample{{T: sc.StartTime().Add(sc.Step), Load: 25, Ready: 2, Desired: 3, Needed: 4}}
		res.PerWorkload[leadName] = m
		return res, err
	}
	var buf bytes.Buffer
	if err := execute(context.Background(), rc, &buf); err != nil {
		t.Fatal(err)
	}
	rows := readTimeline(t, filepath.Join(rc.Out, "timelines", "t__hpa__n-a__r0__frontend.csv"))
	if len(rows) != 2 || rows[1][8] != "1" || rows[1][7] != "20" {
		t.Fatalf("rows %v", rows)
	}
}
