package sleeptime

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"contextos/internal/dreamrsi"
	"contextos/internal/model"
	"contextos/internal/playbook"
	"contextos/internal/server"
	"contextos/internal/temporal"
)

// Options configures an offline sleep-time consolidation and anticipation pass.
type Options struct {
	MaxEvents  int  `json:"max_events"`
	MaxTraces  int  `json:"max_traces"`
	Prewarm    bool `json:"prewarm"`
	Optimize   bool `json:"optimize"`
	MaxPrewarm int  `json:"max_prewarm"`
	Budget     int  `json:"budget"`
}

// DefaultOptions returns bounded defaults suitable for idle hooks or manual runs.
func DefaultOptions() Options {
	return Options{
		MaxEvents:  100,
		MaxTraces:  50,
		Prewarm:    true,
		Optimize:   true,
		MaxPrewarm: 5,
		Budget:     4000,
	}
}

// Report summarizes what the sleep-time pass updated, reconciled, and pre-warmed.
type Report struct {
	EventsReviewed    int                           `json:"events_reviewed"`
	PlaybookUpdates   playbook.DeltaReport          `json:"playbook_updates"`
	MemoriesReconcile int                           `json:"memories_reconciled"`
	ScenariosFound    int                           `json:"scenarios_found"`
	PolicyOptimized   bool                          `json:"policy_optimized"`
	PolicyPromoted    bool                          `json:"policy_promoted"`
	PrewarmedTasks    []string                      `json:"prewarmed_tasks,omitempty"`
	DurationMs        float64                       `json:"duration_ms"`
	Optimization      *dreamrsi.DreamOptimizationReport `json:"optimization,omitempty"`
}

// HarvestScenarios builds real Dream-RSI replay scenarios from recorded context traces.
func HarvestScenarios(s *server.Service, maxTraces int) []dreamrsi.SimulationScenario {
	if s == nil {
		return nil
	}
	if maxTraces <= 0 {
		maxTraces = 50
	}
	traces, err := s.Store.ListTraces(s.RepoID, maxTraces)
	if err != nil || len(traces) == 0 {
		return nil
	}

	var scenarios []dreamrsi.SimulationScenario
	seen := make(map[string]bool)
	for i, tr := range traces {
		if strings.TrimSpace(tr.Task) == "" || tr.DecisionJSON == "" {
			continue
		}
		if seen[tr.Task] {
			continue
		}
		var plan model.ContextPlan
		if err := json.Unmarshal([]byte(tr.DecisionJSON), &plan); err != nil {
			continue
		}
		if len(plan.Candidates) == 0 {
			continue
		}
		seen[tr.Task] = true

		// Use previously selected items as baseline evidence targets when replaying policies.
		var reqEvidence []string
		baselineTokens := 0
		for _, c := range plan.Selected {
			if c.ID != "" {
				reqEvidence = append(reqEvidence, c.ID)
			}
			baselineTokens += c.Tokens
		}
		if baselineTokens == 0 {
			baselineTokens = tr.SelectedTokens
		}
		budget := tr.Budget
		if budget <= 0 {
			budget = s.DefaultBudget
		}
		scenarios = append(scenarios, dreamrsi.SimulationScenario{
			ID:               "trace-" + itoa(i+1),
			Task:             tr.Task,
			Budget:           budget,
			Candidates:       plan.Candidates,
			RequiredEvidence: reqEvidence,
			BaselineTokens:   baselineTokens,
		})
	}
	return scenarios
}

// RunCycle performs offline reflection, bi-temporal cleanup, Dream-RSI tuning, and cache pre-warming.
func RunCycle(s *server.Service, opts Options) Report {
	start := time.Now()
	if opts.MaxEvents <= 0 {
		opts.MaxEvents = 100
	}
	if opts.MaxTraces <= 0 {
		opts.MaxTraces = 50
	}
	if opts.MaxPrewarm <= 0 {
		opts.MaxPrewarm = 5
	}
	if opts.Budget <= 0 {
		opts.Budget = s.DefaultBudget
	}
	if opts.Budget <= 0 {
		opts.Budget = 4000
	}

	var rep Report
	if s == nil {
		return rep
	}

	// 1. Reflect over latest session events into the ACE delta playbook.
	if sess, err := s.LatestSession(); err == nil && sess != nil {
		if events, err := s.Store.ListEvents(sess.ID, opts.MaxEvents); err == nil && len(events) > 0 {
			rep.EventsReviewed = len(events)
			ops := playbook.DistillFromEvents(events, s.Repo.Revision, s.Repo.Path)
			if len(ops) > 0 {
				if pb, err := playbook.Load(s.Repo.Path); err == nil {
					rep.PlaybookUpdates = pb.ApplyDeltas(ops)
					_ = pb.Save(s.Repo.Path)
				}
			}
		}
	}

	// 2. Backfill bi-temporal timestamps and close windows for already-invalidated memories.
	if mems, err := s.Store.ListMemories(s.RepoID, 500); err == nil {
		now := time.Now().UTC()
		for _, m := range mems {
			changed := false
			if m.CreatedAt == "" || m.ValidAt == "" {
				temporal.EnsureBiTemporalDefaults(&m, now)
				changed = true
			}
			if (m.InvalidatedAtRevision != "" || m.SupersededBy != "") && (m.InvalidAt == "" || m.ExpiredAt == "") {
				temporal.CloseValidityWindow(&m, now, m.InvalidatedAtRevision, m.SupersededBy)
				changed = true
			}
			if changed {
				if err := s.Store.ImportMemory(s.RepoID, m, nil); err == nil {
					rep.MemoriesReconcile++
				}
			}
		}
	}

	// 3. Run Dream-RSI optimization strictly on real harvested trace scenarios.
	scenarios := HarvestScenarios(s, opts.MaxTraces)
	rep.ScenariosFound = len(scenarios)
	if opts.Optimize && len(scenarios) >= 2 {
		sim := dreamrsi.NewReplaySimulator(scenarios)
		cfg := dreamrsi.DefaultOptimizerConfig()
		opt := dreamrsi.NewDreamOptimizer(sim, cfg)
		optRep := opt.Optimize(s.ActivePolicy)
		rep.PolicyOptimized = true
		rep.PolicyPromoted = optRep.PromotedToActive
		rep.Optimization = &optRep
		if optRep.PromotedToActive {
			_ = s.SavePolicy(optRep.WinningPolicy)
		}
	}

	// 4. Pre-warm context cache for the active work item and top high-centrality files.
	if opts.Prewarm {
		tasks := anticipatoryTasks(s, opts.MaxPrewarm)
		for _, task := range tasks {
			if _, err := s.Plan(task, "", opts.Budget); err == nil {
				rep.PrewarmedTasks = append(rep.PrewarmedTasks, task)
			}
		}
	}

	rep.DurationMs = float64(time.Since(start).Microseconds()) / 1000.0
	return rep
}

func anticipatoryTasks(s *server.Service, limit int) []string {
	var tasks []string
	seen := make(map[string]bool)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] || len(tasks) >= limit {
			return
		}
		seen[t] = true
		tasks = append(tasks, t)
	}

	if wi, err := s.CurrentWorkItem(); err == nil && wi != nil {
		add(wi.Title)
	}
	if nodes, err := s.Store.ListNodes(s.RepoID); err == nil && len(nodes) > 0 {
		files := make([]struct {
			path string
			cent float64
		}, 0, len(nodes))
		for _, n := range nodes {
			if n.Kind == "file" && !strings.HasSuffix(n.Path, "_test.go") {
				files = append(files, struct {
					path string
					cent float64
				}{n.Path, n.Centrality})
			}
		}
		sort.SliceStable(files, func(i, j int) bool {
			if files[i].cent != files[j].cent {
				return files[i].cent > files[j].cent
			}
			return files[i].path < files[j].path
		})
		for _, f := range files {
			add(f.path)
			if len(tasks) >= limit {
				break
			}
		}
	}
	return tasks
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
