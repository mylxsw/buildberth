package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunHistoryAndPoolDiagnostics(t *testing.T) {
	f := newFixture(t)
	c := config{project: "sample", profile: "debug", keep: []string{".build"}}
	pool, err := poolName(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(f.home, "pools-v1")
	slot := filepath.Join(root, pool, "1")
	if err := os.MkdirAll(filepath.Join(slot, "src", ".build"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := f.git("rev-parse", "HEAD")
	write(filepath.Join(slot, "state.json"), fmt.Sprintf(
		`{"format":1,"project":"sample","profile":"debug","slot":1,"commit":%q,"clean":true,"exit_code":0}`, commit))
	write(filepath.Join(slot, "src", ".build", "old"), "legacy output")

	status := f.check(f.cmd("status"), 0)
	if !strings.Contains(status, `"pool":"`+pool+`"`) || strings.Contains(status, "pool_config") {
		t.Fatalf("legacy status: %s", status)
	}
	window := statsWindow{"sample", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)}
	legacy, err := collectStats(window)
	if err != nil || len(legacy.Runs) != 0 || len(legacy.Pools) != 1 ||
		legacy.Pools[0].KeepCount != nil || legacy.Latest["sample"].IsZero() {
		t.Fatalf("legacy snapshot: %+v, %v", legacy, err)
	}

	f.check(f.build("test -f .build/old && exit 7"), 7)
	f.check(f.build("test ! -e .build; mkdir .build; cp input .build/new"), 0)
	f.check(f.build("test -f .build/new"), 0)
	f.check(f.build("mkdir extra; touch extra/marker", "--keep", "extra"), 0)
	f.check(f.cmd("run", "--project", "other", "--profile", "debug", "--path", "input", "--", "true"), 0)
	snapshot, err := collectStats(window)
	if err != nil || len(snapshot.Runs) != 4 || len(snapshot.Pools) != 2 {
		t.Fatalf("filtered snapshot: %+v, %v", snapshot, err)
	}
	status = f.check(f.cmd("status"), 0)
	if !strings.Contains(status, `"keep":[".build","extra"]`) {
		t.Fatalf("missing pool key inputs: %s", status)
	}

	r := summarizeStats(window, []machineSnapshot{{name: "nas", data: snapshot}})
	row := r.Stats.Total
	if row.Runs != 4 || row.Succeeded != 3 || row.Failed != 1 || row.Synced != 4 ||
		row.InputReuse != 2 || row.OutputReuse != 2 || row.Unchanged != 2 || row.Written != 2 ||
		row.OutputHitRate == nil || *row.OutputHitRate != 0.5 || row.Sync.Samples != 4 ||
		row.Total.Samples != 4 || row.EstimatedSaved == nil || row.ComparedWarm != 1 || row.BaselineCold != 1 ||
		row.AllocatedBytes == 0 || len(r.Machines[0].Duplicates) != 1 ||
		len(r.Machines[0].Duplicates[0].Pools) != 2 {
		t.Fatalf("statistics: %+v, machine: %+v", row, r.Machines[0])
	}
	late := statsWindow{"sample", window.Until, window.Until.Add(time.Hour)}
	filtered, err := collectStats(late)
	if err != nil || len(filtered.Runs) != 0 || len(filtered.Pools) != 2 || filtered.Latest["sample"].IsZero() {
		t.Fatalf("window must filter runs only: %+v, %v", filtered, err)
	}
	f.check(f.cmd("prune", "--pool", pool, "--apply"), 0)
	pruned, err := collectStats(window)
	if err != nil || len(pruned.Pools) != 1 || len(pruned.Runs) != 4 {
		t.Fatalf("history must survive prune: %+v, %v", pruned, err)
	}
	wire, err := json.Marshal(snapshot)
	if err != nil || bytes.Contains(wire, []byte(commit)) || bytes.Contains(wire, []byte(f.home)) ||
		bytes.Contains(wire, []byte(".build")) || bytes.Contains(wire, []byte("touch extra")) {
		t.Fatalf("snapshot exposes build details: %s, %v", wire, err)
	}
}

func TestHistoryRotationAndConcurrentWriters(t *testing.T) {
	root := t.TempDir()
	event := runEvent{
		Finished: time.Now().UTC(), Pool: "sample-0123456789abcdef01234567", Profile: "debug",
		Exit: 125, Total: 2,
	}
	if err := appendHistory(root, event); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, historyDir)
	path := filepath.Join(dir, historyCurrent)
	line, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	count := historyLimit / len(line)
	fill := bytes.Repeat(line, count)
	fill = append(fill, line[:historyLimit-len(fill)]...)
	// Seed a full generation with a damaged final write and an even older one.
	for name, data := range map[string][]byte{historyCurrent: fill, historyOlder: line} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var writers sync.WaitGroup
	for i := range 16 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			candidate := event
			candidate.Total = float64(i + 10)
			if err := appendHistory(root, candidate); err != nil {
				t.Errorf("append: %v", err)
			}
		}()
	}
	writers.Wait()
	totals := make(map[float64]int)
	rotated, err := readHistory(root, func(event runEvent) { totals[event.Total]++ })
	if err != nil || !rotated || totals[2] != count {
		t.Fatalf("retained historical totals: %v, rotated=%t, err=%v", totals, rotated, err)
	}
	for i := range 16 {
		if totals[float64(i+10)] != 1 {
			t.Fatalf("missing or duplicated writer %d", i)
		}
	}
	for _, file := range []string{historyCurrent, historyOlder} {
		if info, err := os.Stat(filepath.Join(dir, file)); err != nil || info.Size() > historyLimit {
			t.Fatalf("generation exceeded limit: %v, %v", info, err)
		}
	}
}

func TestHistoryRejectsSymlinkWithoutFailingRun(t *testing.T) {
	f := newFixture(t)
	f.check(f.build("true"), 0)
	dir := filepath.Join(f.home, "pools-v1", historyDir)
	target := filepath.Join(f.base, "private")
	if err := os.WriteFile(target, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, historyCurrent)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	f.check(f.build("exit 9"), 9)
	f.check(f.build("true"), 0)
	f.check(f.cmd("stats", "--json"), 125)
	if data, err := os.ReadFile(target); err != nil || string(data) != "preserve" {
		t.Fatalf("modified symlink target: %q, %v", data, err)
	}
}

func TestFleetComputesExactDurationsAndLocalBaselines(t *testing.T) {
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	pool := "sample-0123456789abcdef01234567"
	other := "sample-ffffffffffffffffffffffff"
	event := func(pool string, seconds float64, retained int) runEvent {
		sync := 0.5
		return runEvent{Finished: at, Pool: pool, Profile: "debug", Total: seconds + sync,
			Command: &seconds, Sync: &sync, Synced: true, Retained: retained}
	}
	window := statsWindow{Since: at, Until: at.Add(time.Hour)}
	report := summarizeStats(window, []machineSnapshot{
		{name: "nas", data: statsSnapshot{Runs: []runEvent{
			event(pool, 10, 0), event(pool, 30, 0), event(pool, 4, 1), event(pool, 6, 1), event(other, 7, 0),
		}}},
		{name: "mac", data: statsSnapshot{Runs: []runEvent{event(pool, 100, 1)}}},
		{name: "offline", err: fmt.Errorf("connection failed")},
	})
	row := report.Stats.Total
	if report.Complete || row.Runs != 6 || row.Command.Total != 157 || row.Command.Median != 8.5 ||
		row.EstimatedSaved == nil || *row.EstimatedSaved != 30 || row.ComparedWarm != 2 ||
		row.BaselineCold != 2 || report.Machines[1].Stats.Total.EstimatedSaved != nil ||
		report.Machines[2].Stats != nil {
		t.Fatalf("fleet stats: %+v, machines: %+v", row, report.Machines)
	}
	if !window.includes(at) || window.includes(window.Until) {
		t.Fatal("unexpected interval boundaries")
	}
}

func TestFleetSnapshotSSHCollection(t *testing.T) {
	f := newFixture(t)
	f.check(f.build("true"), 0)
	f.check(f.build("exit 4"), 4)
	remoteHome := filepath.Join(f.base, "remote")
	t.Setenv("REMOTE_STATS_HOME", remoteHome)
	t.Setenv("BUILDBERTH_HOME", remoteHome)
	f.check(f.build("true"), 0)
	t.Setenv("BUILDBERTH_HOME", filepath.Join(f.base, "air"))
	f.check(f.build("exit 5"), 5)
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	snapshot := f.check(f.cmd("stats", "--snapshot", "--project", "sample", "--until", until), 0)
	f.write("air snapshot.json", snapshot)
	saved := "air=" + filepath.Join(f.repo, "air snapshot.json")
	t.Setenv("BUILDBERTH_HOME", f.home)
	t.Setenv("BB_TEST_BIN", f.bin)
	shim := filepath.Join(f.base, "bin")
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.write("../bin/buildberth", "#!/bin/sh\nBB_TEST_PROCESS=1 exec \"$BB_TEST_BIN\" \"$@\"\n")
	f.write("../bin/ssh", `#!/bin/sh
while [ "$1" = "-T" ] || [ "$1" = "-o" ]; do
  case "$1" in -T) shift ;; -o) shift 2 ;; esac
done
[ "$1" = "mac-pro" ] || exit 255
BUILDBERTH_HOME="$REMOTE_STATS_HOME" exec sh -c "$2"
`)
	for _, executable := range []string{"ssh", "buildberth"} {
		if err := os.Chmod(filepath.Join(shim, executable), 0700); err != nil {
			t.Fatal(err)
		}
	}
	data := f.check(f.cmd("stats", "--json", "--project", "sample", "--machine", "nas", "--until", until,
		"--ssh", "pro=mac-pro", "--from", saved, "--ssh", "mini=mac-mini"), 125)
	var report statsReport
	if err := json.Unmarshal([]byte(data), &report); err != nil || report.Complete ||
		len(report.Machines) != 4 || report.Stats.Total.Runs != 4 || report.Stats.Total.Failed != 2 ||
		report.Machines[0].Stats == nil || report.Machines[1].Stats == nil ||
		report.Machines[1].Stats.Total.Runs != 1 || report.Machines[2].Stats == nil ||
		report.Machines[2].Stats.Total.Failed != 1 || report.Machines[3].Error == "" {
		t.Fatalf("SSH fleet report: %s, %v", data, err)
	}
	mismatch := f.check(f.cmd("stats", "--json", "--until", until, "--from", saved), 125)
	if err := json.Unmarshal([]byte(mismatch), &report); err != nil || report.Complete ||
		len(report.Machines) != 2 || report.Machines[1].Error != "statistics snapshot uses a different project or time window" {
		t.Fatalf("mismatched snapshot: %s, %v", mismatch, err)
	}
	f.check(f.cmd("stats", "--from", saved), 2)
	f.check(f.cmd("stats", "--ssh", "bad=-oProxyCommand"), 2)
	f.check(f.cmd("stats", "--ssh", "bad=mac-pro;touch"), 2)
	f.check(f.cmd("stats", "--machine", "nas", "--ssh", "nas=mac-pro"), 2)
}
