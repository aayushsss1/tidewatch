package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aayushsss1/tidewatch/sim/harness"
	"github.com/aayushsss1/tidewatch/sim/scenario"
)

// timelineHeader is the schema of a timeline CSV: one row per step of one run and workload.
// t is the end of the step, and load_rps is the load over (t - step, t], the same slot
// semantics as the cluster's Sample. baseline_desired is the engine's desired replicas
// without overrides (Tidewatch configs only) and override_floor the highest active override
// floor; both are empty when not defined. capacity_rps is ready_replicas x pod capacity, and
// breach is 1 when load_rps exceeds it (the harness's own breach test).
var timelineHeader = []string{
	"t", "load_rps", "needed_replicas", "ready_replicas", "desired_replicas",
	"baseline_desired", "override_floor", "capacity_rps", "breach",
}

// timelinePath is the file of one run and workload under <out>/timelines.
func timelinePath(out string, p plannedRun, scenarioName, workload string) string {
	// Guardrails of a controller baseline is "n/a"; a slash must not become a path separator.
	name := strings.Join([]string{scenarioName, p.Config, p.Guardrails, "r" + strconv.Itoa(p.Repeat), workload}, "__")
	return filepath.Join(out, "timelines", strings.ReplaceAll(name, "/", "-")+".csv")
}

// withTimelines wraps an executor so that, with --timeline, each finished run also writes its
// timelines; a write error fails the run.
func (rc *runConfig) withTimelines(exec executor) executor {
	if !rc.Timeline {
		return exec
	}
	return func(ctx context.Context, sc *scenario.Scenario, p plannedRun, seed int64) (harness.Result, error) {
		res, err := exec(ctx, sc, p, seed)
		if err != nil {
			return res, err
		}
		return res, writeTimelines(rc.Out, sc, p, res)
	}
}

// writeTimelines writes one timeline CSV per workload of a finished run.
func writeTimelines(out string, sc *scenario.Scenario, p plannedRun, res harness.Result) error {
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	if err := os.MkdirAll(filepath.Join(out, "timelines"), 0o750); err != nil {
		return err
	}
	for _, w := range sc.Workloads {
		m, ok := res.PerWorkload[w.Name]
		if !ok {
			continue
		}
		rows := [][]string{timelineHeader}
		for _, s := range m.Samples {
			base, floor := "", ""
			if ex, ok := res.Timeline[w.Name][s.T]; ok {
				base = strconv.Itoa(int(ex.BaselineDesired))
				if ex.OverrideFloor > 0 {
					floor = strconv.Itoa(int(ex.OverrideFloor))
				}
			}
			capacity := float64(s.Ready) * w.Capacity
			breach := "0"
			if s.Load > capacity {
				breach = "1"
			}
			rows = append(rows, []string{
				s.T.UTC().Format(time.RFC3339), f(s.Load), strconv.Itoa(int(s.Needed)), strconv.Itoa(int(s.Ready)),
				strconv.Itoa(int(s.Desired)), base, floor, f(capacity), breach,
			})
		}
		if err := writeCSVFile(timelinePath(out, p, res.Scenario, w.Name), rows); err != nil {
			return fmt.Errorf("timeline: %w", err)
		}
	}
	return nil
}

// writeCSVFile writes rows to path, replacing any earlier file (a rerun overwrites its timeline).
func writeCSVFile(path string, rows [][]string) error {
	f, err := os.Create(path) //nolint:gosec // output path
	if err != nil {
		return err
	}
	err = csv.NewWriter(f).WriteAll(rows)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
