package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

type statsSource struct {
	name, target string
	file         bool
}

var sshTarget = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]*@)?[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func statsCLI(fs *flag.FlagSet, args []string) (int, error) {
	var project, since, until, machine string
	var asJSON, snapshot bool
	var inputs []statsSource
	fs.StringVar(&project, "project", "", "filter history and storage by project")
	fs.StringVar(&since, "since", "", "inclusive RFC3339 start (default 30 days before --until)")
	fs.StringVar(&until, "until", "", "exclusive RFC3339 end (default now)")
	fs.StringVar(&machine, "machine", "", "label the local machine (default hostname)")
	fs.BoolVar(&asJSON, "json", false, "write a structured statistics report")
	fs.BoolVar(&snapshot, "snapshot", false, "export a path-free local snapshot for fleet collection")
	fs.Func("ssh", "also collect from NAME=SSH_ALIAS or NAME=USER@HOST (repeatable)", func(value string) error {
		name, target, ok := strings.Cut(value, "=")
		if !ok || !valid(name) || !sshTarget.MatchString(target) {
			return errors.New("expected a simple machine name and SSH alias or user@host")
		}
		inputs = append(inputs, statsSource{name: name, target: target})
		return nil
	})
	fs.Func("from", "include a saved snapshot as NAME=FILE (repeatable, requires --until)", func(value string) error {
		name, target, ok := strings.Cut(value, "=")
		if !ok || !valid(name) || target == "" {
			return errors.New("expected a simple machine name and a snapshot file")
		}
		inputs = append(inputs, statsSource{name: name, target: target, file: true})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if fs.NArg() != 0 || (project != "" && !valid(project)) {
		return 2, errors.New("invalid statistics arguments")
	}
	if snapshot && (len(inputs) != 0 || machine != "" || asJSON) {
		return 2, errors.New("--snapshot accepts only project and time filters")
	}
	window, err := parseStatsWindow(project, since, until, time.Now())
	if err != nil {
		return 2, err
	}
	if snapshot {
		data, err := collectStats(window)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(data)
		}
		if err != nil {
			return 125, err
		}
		return 0, nil
	}
	if machine == "" {
		machine, _ = os.Hostname()
		if !valid(machine) {
			machine = "local"
		}
	}
	if !valid(machine) {
		return 2, errors.New("expected a simple local machine name")
	}
	names := map[string]bool{machine: true}
	targets := make(map[statsSource]bool)
	for _, input := range inputs {
		key := statsSource{target: input.target, file: input.file}
		if names[input.name] || targets[key] {
			return 2, errors.New("duplicate machine label or statistics source")
		}
		if input.file && until == "" {
			return 2, errors.New("--from requires the same --until used to export the snapshot")
		}
		names[input.name], targets[key] = true, true
	}

	sources := make([]machineSnapshot, len(inputs)+1)
	var workers sync.WaitGroup
	for i, input := range inputs {
		workers.Add(1)
		go func() {
			defer workers.Done()
			var data statsSnapshot
			var err error
			if input.file {
				data, err = loadStats(input.target, window)
			} else {
				data, err = fetchStats(input.target, window)
			}
			sources[i+1] = machineSnapshot{input.name, data, err}
		}()
	}
	local, localErr := collectStats(window)
	sources[0] = machineSnapshot{machine, local, localErr}
	workers.Wait()
	report := summarizeStats(window, sources)
	if asJSON {
		err = json.NewEncoder(os.Stdout).Encode(report)
	} else {
		err = writeStats(os.Stdout, report)
	}
	if err != nil {
		return 125, err
	}
	if !report.Complete {
		return 125, errors.New("statistics are incomplete; see machine errors")
	}
	return 0, nil
}

func parseStatsWindow(project, since, until string, now time.Time) (statsWindow, error) {
	end := now
	var err error
	if until != "" {
		end, err = time.Parse(time.RFC3339, until)
		if err != nil {
			return statsWindow{}, errors.New("--until must be an RFC3339 timestamp")
		}
	}
	start := end.Add(-30 * 24 * time.Hour)
	if since != "" {
		start, err = time.Parse(time.RFC3339, since)
		if err != nil {
			return statsWindow{}, errors.New("--since must be an RFC3339 timestamp")
		}
	}
	if !start.Before(end) || start.UTC().Year() < 0 || end.UTC().Year() > 9999 {
		return statsWindow{}, errors.New("--since must precede --until within the RFC3339 range")
	}
	return statsWindow{project, start.UTC(), end.UTC()}, nil
}

const snapshotLimit = 16 << 20

type snapshotBuffer struct{ buffer bytes.Buffer }

func (b *snapshotBuffer) Write(p []byte) (int, error) {
	if b.buffer.Len()+len(p) > snapshotLimit {
		return 0, errors.New("statistics snapshot exceeds 16 MiB")
	}
	return b.buffer.Write(p)
}

func fetchStats(target string, window statsWindow) (statsSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// All interpolated tokens are validated labels or normalized RFC3339 timestamps.
	args := " stats --snapshot --since " + window.Since.Format(time.RFC3339Nano) +
		" --until " + window.Until.Format(time.RFC3339Nano)
	if window.Project != "" {
		args += " --project " + window.Project
	}
	command := `if command -v buildberth >/dev/null 2>&1; then exec buildberth` + args +
		`; elif [ -x "$HOME/.local/bin/buildberth" ]; then exec "$HOME/.local/bin/buildberth"` + args +
		`; else exec "$HOME/go/bin/buildberth"` + args + "; fi"
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", target, command)
	cmd.WaitDelay = time.Second
	var stdout snapshotBuffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("collection timed out: %w", ctx.Err())
		}
		return statsSnapshot{}, fmt.Errorf("SSH collection failed: %w", err)
	}
	return decodeSnapshot(stdout.buffer.Bytes(), window)
}

func loadStats(path string, window statsWindow) (statsSnapshot, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return statsSnapshot{}, fmt.Errorf("open statistics snapshot: %w", errors.Unwrap(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return statsSnapshot{}, errors.New("expected a regular statistics snapshot file")
	}
	if info.Size() > snapshotLimit {
		return statsSnapshot{}, errors.New("statistics snapshot exceeds 16 MiB")
	}
	var data snapshotBuffer
	if _, err := io.Copy(&data, f); err != nil {
		return statsSnapshot{}, errors.New("could not read statistics snapshot within 16 MiB")
	}
	return decodeSnapshot(data.buffer.Bytes(), window)
}

func decodeSnapshot(raw []byte, window statsWindow) (statsSnapshot, error) {
	var data statsSnapshot
	if err := json.Unmarshal(raw, &data); err != nil || !validSnapshot(data) {
		return statsSnapshot{}, errors.New("invalid or incompatible statistics snapshot")
	}
	if data.Window.Project != window.Project || !data.Window.Since.Equal(window.Since) || !data.Window.Until.Equal(window.Until) {
		return statsSnapshot{}, errors.New("statistics snapshot uses a different project or time window")
	}
	return data, nil
}

func validSnapshot(s statsSnapshot) bool {
	window := s.Window
	matches := func(project string) bool {
		return valid(project) && (window.Project == "" || project == window.Project)
	}
	if s.Format != 1 || s.CapturedAt.IsZero() || !window.Since.Before(window.Until) ||
		s.Latest == nil || s.Pools == nil || s.Runs == nil {
		return false
	}
	for _, event := range s.Runs {
		if !event.valid() || !matches(poolProject(event.Pool)) || !window.includes(event.Finished) {
			return false
		}
	}
	for i, pool := range s.Pools {
		if !matches(pool.Project) || !valid(pool.Profile) || !poolPattern.MatchString(pool.Pool) ||
			poolProject(pool.Pool) != pool.Project || pool.Slots < 1 || pool.Slots > 32 ||
			pool.AllocatedBytes < 0 || pool.LastState.IsZero() ||
			(i > 0 && compareStatsPools(s.Pools[i-1], pool) >= 0) {
			return false
		}
	}
	for project, at := range s.Latest {
		if !matches(project) || at.IsZero() {
			return false
		}
	}
	return true
}

func writeStats(out io.Writer, report statsReport) error {
	var body strings.Builder
	fmt.Fprintf(&body, "Runs completed in [%s, %s)\n", report.Window.Since.Format(time.RFC3339Nano), report.Window.Until.Format(time.RFC3339Nano))
	if report.Window.Project != "" {
		fmt.Fprintf(&body, "Project: %s\n", report.Window.Project)
	}
	fmt.Fprintln(&body, "Reuse counts use completed syncs. Cold/warm costs use sync + command for successful runs.")
	fmt.Fprintln(&body, "Estimated savings compare observed durations within each machine and pool.")
	if len(report.Machines) > 1 {
		title := "Fleet"
		if !report.Complete {
			title += " (available machines only)"
		}
		writeScope(&body, title, report.Stats)
	}
	for _, m := range report.Machines {
		if m.Error != "" {
			fmt.Fprintf(&body, "\n%s: %s\n", m.Machine, m.Error)
			continue
		}
		writeScope(&body, m.Machine, *m.Stats)
		fmt.Fprintf(&body, "  Snapshot collected: %s · oldest retained run: %s", activityText(m.CapturedAt), activityText(m.OldestRecorded))
		if m.Rotated {
			fmt.Fprint(&body, " (history rotated)")
		}
		fmt.Fprintln(&body)
		for _, group := range m.Duplicates {
			fmt.Fprintf(&body, "  Multiple pools for %s/%s: %s combined\n", group.Project, group.Profile, bytesText(group.AllocatedBytes))
			for _, pool := range m.Pools {
				if pool.Project != group.Project || pool.Profile != group.Profile {
					continue
				}
				scope := pool.Scope
				if pool.SelectedPaths > 0 {
					scope = fmt.Sprintf("%s (%d selected)", scope, pool.SelectedPaths)
				}
				key := "keep/Swift unknown"
				if pool.KeepCount != nil && pool.Swift != nil {
					key = fmt.Sprintf("keep=%d swift=%t", *pool.KeepCount, *pool.Swift)
				}
				fmt.Fprintf(&body, "    %s  %s  slots=%d  %s, %s\n", pool.Pool, bytesText(pool.AllocatedBytes), pool.Slots, scope, key)
			}
		}
	}
	_, err := io.WriteString(out, body.String())
	return err
}

func writeScope(out *strings.Builder, title string, stats scopeStats) {
	fmt.Fprintf(out, "\n%s\n", title)
	writeStatsRow(out, "Total", stats.Total)
	for _, project := range stats.Projects {
		writeStatsRow(out, project.Project, project.statsRow)
	}
}

func writeStatsRow(out *strings.Builder, title string, row statsRow) {
	fmt.Fprintf(out, "  %s: %d runs, %d succeeded, %d failed · %s allocated · last active %s\n",
		title, row.Runs, row.Succeeded, row.Failed, bytesText(row.AllocatedBytes), activityText(row.LastActive))
	if row.Runs == 0 {
		return
	}
	fmt.Fprintf(out, "    Input reuse %d/%d runs (%d unchanged / %d written files) · retained-output hits %d/%d runs\n",
		row.InputReuse, row.Synced, row.Unchanged, row.Written, row.OutputReuse, row.Synced)
	fmt.Fprintf(out, "    Duration (total / mean / median): run %s · sync %s · command %s · wait %s\n",
		durationText(row.Total), durationText(row.Sync), durationText(row.Command), durationText(row.Wait))
	fmt.Fprintf(out, "    Cold %s · warm %s", durationText(row.Cold), durationText(row.Warm))
	if row.EstimatedSaved != nil {
		fmt.Fprintf(out, " · estimated saved %+.3fs (%d warm runs, %d cold baselines)", *row.EstimatedSaved, row.ComparedWarm, row.BaselineCold)
	} else {
		fmt.Fprint(out, " · savings unavailable (no paired samples)")
	}
	fmt.Fprintln(out)
}

func durationText(d durationStats) string {
	if d.Samples == 0 {
		return "—"
	}
	return fmt.Sprintf("%.3f/%.3f/%.3fs (n=%d)", d.Total, d.Mean, d.Median, d.Samples)
}

func activityText(at *time.Time) string {
	if at == nil {
		return "—"
	}
	return at.Format(time.RFC3339)
}

func bytesText(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	}
	if n >= 1<<20 {
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	}
	if n >= 1<<10 {
		return fmt.Sprintf("%.2f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
