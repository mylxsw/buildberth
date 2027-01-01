package main

import (
	"cmp"
	"slices"
	"time"
)

type statsWindow struct {
	Project string    `json:"project,omitempty"`
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
}

func (w statsWindow) includes(at time.Time) bool { return !at.Before(w.Since) && at.Before(w.Until) }

type statsSnapshot struct {
	Format         int                  `json:"format"`
	Window         statsWindow          `json:"window"`
	CapturedAt     time.Time            `json:"captured_at"`
	OldestRecorded *time.Time           `json:"oldest_recorded_at"`
	Rotated        bool                 `json:"history_rotated"`
	Latest         map[string]time.Time `json:"latest_by_project"`
	Pools          []statsPool          `json:"pools"`
	Runs           []runEvent           `json:"runs"`
}

type statsPool struct {
	Project        string    `json:"project"`
	Profile        string    `json:"profile"`
	Pool           string    `json:"pool"`
	Slots          int       `json:"slots"`
	AllocatedBytes int64     `json:"allocated_bytes"`
	LastState      time.Time `json:"last_state_at"`
	Scope          string    `json:"input_scope"`
	SelectedPaths  int       `json:"selected_paths,omitempty"`
	KeepCount      *int      `json:"keep_count"`
	Swift          *bool     `json:"swift"`
}

type poolIdentity struct{ project, profile, pool string }

func collectStats(window statsWindow) (statsSnapshot, error) {
	snapshot := statsSnapshot{
		Format: 1, Window: window, Latest: make(map[string]time.Time),
		Pools: []statsPool{}, Runs: []runEvent{},
	}
	root, err := poolRoot()
	if err != nil {
		return snapshot, err
	}
	pools := make(map[poolIdentity]statsPool)
	err = scanSlotUsage(root, window.Project, make(map[fileID]struct{}), func(slot slotUsage, state *record) {
		id := poolIdentity{slot.Project, slot.Profile, slot.Pool}
		p := pools[id]
		p.Slots++
		p.AllocatedBytes += slot.AllocatedBytes
		// Refresh scope from the latest slot and key metadata from any updated slot.
		if state.savedAt.After(p.LastState) {
			p.Project, p.Profile, p.Pool = slot.Project, slot.Profile, slot.Pool
			p.LastState = state.savedAt.UTC()
			p.Scope = "commit"
			p.SelectedPaths = len(state.Paths)
			switch {
			case state.Input == "worktree":
				p.Scope = "worktree"
			case state.Subdir != "":
				p.Scope = "subdir"
			case len(state.Paths) != 0:
				p.Scope = "paths"
			}
		}
		if state.PoolConfig != nil {
			count := len(state.PoolConfig.Keep)
			p.KeepCount, p.Swift = &count, &state.PoolConfig.Swift
		}
		pools[id] = p
		snapshot.noteActivity(slot.Project, p.LastState)
	})
	if err != nil {
		return snapshot, err
	}
	for _, pool := range pools {
		snapshot.Pools = append(snapshot.Pools, pool)
	}
	slices.SortFunc(snapshot.Pools, compareStatsPools)
	snapshot.Rotated, err = readHistory(root, func(event runEvent) {
		if snapshot.OldestRecorded == nil || event.Finished.Before(*snapshot.OldestRecorded) {
			snapshot.OldestRecorded = &event.Finished
		}
		project := poolProject(event.Pool)
		if window.Project != "" && window.Project != project {
			return
		}
		snapshot.noteActivity(project, event.Finished)
		if window.includes(event.Finished) {
			snapshot.Runs = append(snapshot.Runs, event)
		}
	})
	snapshot.CapturedAt = time.Now().UTC()
	return snapshot, err
}

func compareStatsPools(a, b statsPool) int {
	return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Profile, b.Profile), cmp.Compare(a.Pool, b.Pool))
}

func (s *statsSnapshot) noteActivity(project string, at time.Time) {
	if at.After(s.Latest[project]) {
		s.Latest[project] = at
	}
}

type durationStats struct {
	Samples int     `json:"samples"`
	Total   float64 `json:"total_s"`
	Mean    float64 `json:"mean_s"`
	Median  float64 `json:"median_s"`
}

type statsRow struct {
	Runs           int           `json:"runs"`
	Succeeded      int           `json:"succeeded"`
	Failed         int           `json:"failed"`
	Synced         int           `json:"synced_runs"`
	InputReuse     int           `json:"input_reuse_runs"`
	OutputReuse    int           `json:"output_reuse_runs"`
	InputReuseRate *float64      `json:"input_reuse_rate"`
	OutputHitRate  *float64      `json:"output_hit_rate"`
	Unchanged      int64         `json:"unchanged_files"`
	Written        int64         `json:"written_files"`
	Total          durationStats `json:"total"`
	Wait           durationStats `json:"wait"`
	Sync           durationStats `json:"sync"`
	Command        durationStats `json:"command"`
	Cold           durationStats `json:"cold_sync_plus_command"`
	Warm           durationStats `json:"warm_sync_plus_command"`
	EstimatedSaved *float64      `json:"estimated_saved_s"`
	BaselineCold   int           `json:"baseline_cold_runs"`
	ComparedWarm   int           `json:"compared_warm_runs"`
	AllocatedBytes int64         `json:"allocated_bytes"`
	LastActive     *time.Time    `json:"last_active_at"`
}

type projectStats struct {
	Project string `json:"project"`
	statsRow
}

type scopeStats struct {
	Total    statsRow       `json:"total"`
	Projects []projectStats `json:"projects"`
}

type duplicatePools struct {
	Project        string   `json:"project"`
	Profile        string   `json:"profile"`
	Pools          []string `json:"pools"`
	AllocatedBytes int64    `json:"allocated_bytes"`
}

type machineStats struct {
	Machine        string           `json:"machine"`
	Error          string           `json:"error,omitempty"`
	CapturedAt     *time.Time       `json:"captured_at,omitempty"`
	OldestRecorded *time.Time       `json:"oldest_recorded_at"`
	Rotated        bool             `json:"history_rotated"`
	Stats          *scopeStats      `json:"stats,omitempty"`
	Pools          []statsPool      `json:"pools,omitempty"`
	Duplicates     []duplicatePools `json:"duplicate_pools,omitempty"`
}

type statsReport struct {
	Format   int            `json:"format"`
	Window   statsWindow    `json:"window"`
	Complete bool           `json:"complete"`
	Stats    scopeStats     `json:"stats"`
	Machines []machineStats `json:"machines"`
}

type durationSamples []float64

func (samples durationSamples) stats() durationStats {
	n := len(samples)
	result := durationStats{Samples: n}
	if n == 0 {
		return result
	}
	slices.Sort(samples)
	for _, sample := range samples {
		result.Total += sample
	}
	result.Mean = result.Total / float64(n)
	result.Median = (samples[(n-1)/2] + samples[n/2]) / 2
	return result
}

type comparisons struct {
	cold durationSamples
	warm durationSamples
}

func (c *comparisons) add(event runEvent) {
	if event.Exit != 0 || event.Command == nil {
		return
	}
	seconds := *event.Sync + *event.Command
	if event.Retained > 0 {
		c.warm = append(c.warm, seconds)
	} else {
		c.cold = append(c.cold, seconds)
	}
}

type statsAccumulator struct {
	statsRow
	total, wait, sync, command durationSamples
	comparisons
}

func (s *statsAccumulator) add(event runEvent) {
	s.Runs++
	s.total = append(s.total, event.Total)
	s.wait = append(s.wait, event.Wait)
	if event.Exit == 0 {
		s.Succeeded++
	} else {
		s.Failed++
	}
	if event.Sync != nil {
		s.sync = append(s.sync, *event.Sync)
	}
	if event.Command != nil {
		s.command = append(s.command, *event.Command)
	}
	if event.Synced {
		s.Synced++
		if event.Unchanged > 0 {
			s.InputReuse++
		}
		if event.Retained > 0 {
			s.OutputReuse++
		}
		s.Unchanged += int64(event.Unchanged)
		s.Written += int64(event.Written)
	}
	s.comparisons.add(event)
}

func (s *statsAccumulator) addEstimate(cold, warm durationStats) {
	if s.EstimatedSaved == nil {
		s.EstimatedSaved = new(float64)
	}
	*s.EstimatedSaved += cold.Median*float64(warm.Samples) - warm.Total
	s.BaselineCold += cold.Samples
	s.ComparedWarm += warm.Samples
}

func (s *statsAccumulator) noteActivity(at time.Time) {
	if s.LastActive == nil || at.After(*s.LastActive) {
		s.LastActive = &at
	}
}

func (s *statsAccumulator) summarize() statsRow {
	result := s.statsRow
	result.Total, result.Wait, result.Sync, result.Command = s.total.stats(), s.wait.stats(), s.sync.stats(), s.command.stats()
	result.Cold, result.Warm = s.cold.stats(), s.warm.stats()
	if s.Synced != 0 {
		input := float64(s.InputReuse) / float64(s.Synced)
		output := float64(s.OutputReuse) / float64(s.Synced)
		result.InputReuseRate, result.OutputHitRate = &input, &output
	}
	return result
}

type scopeAccumulator struct {
	total    statsAccumulator
	projects map[string]*statsAccumulator
}

func (s *scopeAccumulator) project(name string) *statsAccumulator {
	if s.projects == nil {
		s.projects = make(map[string]*statsAccumulator)
	}
	if s.projects[name] == nil {
		s.projects[name] = &statsAccumulator{}
	}
	return s.projects[name]
}

func (s *scopeAccumulator) summarize() *scopeStats {
	report := &scopeStats{Total: s.total.summarize(), Projects: []projectStats{}}
	for name, project := range s.projects {
		report.Projects = append(report.Projects, projectStats{name, project.summarize()})
	}
	slices.SortFunc(report.Projects, func(a, b projectStats) int { return cmp.Compare(a.Project, b.Project) })
	return report
}

func (s *scopeAccumulator) add(snapshot statsSnapshot) {
	for _, event := range snapshot.Runs {
		project := poolProject(event.Pool)
		s.total.add(event)
		s.project(project).add(event)
	}
	for name, at := range snapshot.Latest {
		s.total.noteActivity(at)
		s.project(name).noteActivity(at)
	}
	for _, pool := range snapshot.Pools {
		s.total.AllocatedBytes += pool.AllocatedBytes
		s.project(pool.Project).AllocatedBytes += pool.AllocatedBytes
	}
}

type machineSnapshot struct {
	name string
	data statsSnapshot
	err  error
}

func summarizeStats(window statsWindow, sources []machineSnapshot) statsReport {
	report := statsReport{Format: 1, Window: window, Complete: true, Machines: []machineStats{}}
	var fleet scopeAccumulator
	for _, source := range sources {
		m := machineStats{Machine: source.name}
		if source.err != nil {
			m.Error = source.err.Error()
			report.Complete = false
			report.Machines = append(report.Machines, m)
			continue
		}
		m.OldestRecorded, m.Rotated = source.data.OldestRecorded, source.data.Rotated
		m.CapturedAt = &source.data.CapturedAt
		m.Pools = source.data.Pools
		m.Duplicates = findDuplicatePools(m.Pools)
		var current scopeAccumulator
		fleet.add(source.data)
		current.add(source.data)
		samples := make(map[poolIdentity]*comparisons)
		for _, event := range source.data.Runs {
			if event.Exit != 0 {
				continue
			}
			id := poolIdentity{poolProject(event.Pool), event.Profile, event.Pool}
			if samples[id] == nil {
				samples[id] = &comparisons{}
			}
			samples[id].add(event)
		}
		// Visit estimates in a stable order to keep floating-point sums reproducible.
		keys := make([]poolIdentity, 0, len(samples))
		for pool := range samples {
			keys = append(keys, pool)
		}
		slices.SortFunc(keys, func(a, b poolIdentity) int {
			return cmp.Or(cmp.Compare(a.pool, b.pool), cmp.Compare(a.profile, b.profile))
		})
		for _, pool := range keys {
			data := samples[pool]
			if len(data.cold) == 0 || len(data.warm) == 0 {
				continue
			}
			cold, warm := data.cold.stats(), data.warm.stats()
			for _, row := range []*statsAccumulator{&current.total, current.project(pool.project), &fleet.total, fleet.project(pool.project)} {
				row.addEstimate(cold, warm)
			}
		}
		m.Stats = current.summarize()
		report.Machines = append(report.Machines, m)
	}
	report.Stats = *fleet.summarize()
	return report
}

func findDuplicatePools(pools []statsPool) []duplicatePools {
	var duplicates []duplicatePools
	for len(pools) > 0 {
		first := pools[0]
		group := duplicatePools{Project: first.Project, Profile: first.Profile}
		for len(pools) > 0 && pools[0].Project == first.Project && pools[0].Profile == first.Profile {
			group.Pools = append(group.Pools, pools[0].Pool)
			group.AllocatedBytes += pools[0].AllocatedBytes
			pools = pools[1:]
		}
		if len(group.Pools) > 1 {
			duplicates = append(duplicates, group)
		}
	}
	return duplicates
}
