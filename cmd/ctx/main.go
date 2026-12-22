package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentpkg "contextos/internal/agent"
	correctness_bench "contextos/benchmarks/correctness"
	"contextos/internal/doctor"
	"contextos/internal/dreamrsi"
	"contextos/internal/gitidx"
	"contextos/internal/hook"
	"contextos/internal/integrations"
	"contextos/internal/model"
	"contextos/internal/playbook"
	"contextos/internal/report"
	"contextos/internal/retrieval"
	"contextos/internal/router"
	"contextos/internal/saas/client"
	"contextos/internal/server"
	"contextos/internal/sleeptime"
	"contextos/internal/store"
	"contextos/internal/ui"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		return
	}
	sub := os.Args[1]
	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	repo := fs.String("repo", ".", "repository path")
	port := fs.Int("port", 8765, "HTTP server port for UI dashboard")
	dbPath := fs.String("db", "", "database or storage path")
	storage := fs.String("storage", "", "storage engine: sqlite or file (or CONTEXTOS_STORAGE)")
	autoPrune := fs.Bool("auto-prune", false, "opt-in automatic storage pruning (or CONTEXTOS_AUTO_PRUNE=1)")
	task := fs.String("task", "", "task text")
	modelName := fs.String("model", "", "model name")
	budget := fs.Int("budget", 4000, "token budget")
	kind := fs.String("kind", "fact", "memory kind")
	content := fs.String("content", "", "memory content")
	authority := fs.String("authority", "inference", "memory authority")
	id := fs.String("id", "", "memory id")
	target := fs.String("target", "", "handoff target model")
	agent := fs.String("agent", "", "agent/session name")
	sessionID := fs.String("session", "", "session id")
	eventType := fs.String("event", "", "event type")
	title := fs.String("title", "", "work item title")
	payload := fs.String("payload", "", "event payload")
	render := fs.Bool("render", false, "render plan as context text")
	fromStorage := fs.String("from", "", "source storage for migration (sqlite or file)")
	toStorage := fs.String("to", "", "target storage for migration (sqlite or file)")
	fromPath := fs.String("from-path", "", "custom source storage path")
	toPath := fs.String("to-path", "", "custom target storage path")
	keepDays := fs.Int("keep-days", 30, "days to retain ephemeral records for ctx gc")
	dryRun := fs.Bool("dry-run", false, "dry-run for ctx gc")
	format := fs.String("format", "markdown", "output format for report: markdown or json")
	outputFile := fs.String("output", "", "output file path for report/publish")
	topK := fs.Int("top", 20, "maximum number of evidence candidates to retrieve")
	showTrace := fs.Bool("trace", false, "display retrieval stage provenance and scores")
	suite := fs.String("suite", "all", "benchmark suite: all, paraphrase, identifier-ablation, adversarial, mse, admission, retrieval, sufficiency, verification, abstention")
	manifest := fs.String("manifest", "", "path to benchmark manifest JSON")
	runID := fs.String("run-id", "R18-MSE-CORRECTNESS-001", "benchmark run ID")
	reportFormat := fs.String("report", "", "report format: markdown or json (alias for -format)")
	remoteServer := fs.String("server", "", "remote ContextOS SaaS Gateway URL (or CONTEXTOS_URL)")
	remoteKey := fs.String("api-key", "", "API key for remote ContextOS SaaS Gateway (or CONTEXTOS_API_KEY)")
	action := fs.String("action", "list", "playbook action: list, add, helpful, harmful, render")
	section := fs.String("section", "strategy", "playbook section: strategy, constraint, pitfall, verification")
	prewarm := fs.Bool("prewarm", true, "pre-warm active context cache during ctx sleep")
	optimize := fs.Bool("optimize", true, "optimize Dream-RSI policy from real traces during ctx sleep")

	args := os.Args[2:]
	if sub == "bench" && len(args) > 0 {
		switch args[0] {
		case "correctness":
			args = args[1:]
		case "retrieval":
			args = args[1:]
			*suite = "retrieval"
		case "mse":
			args = args[1:]
			*suite = "mse"
		}
	}
	_ = fs.Parse(args)
	if *reportFormat != "" {
		*format = *reportFormat
	}
	dp := *dbPath
	if dp == "" && os.Getenv("CONTEXTOS_DB") != "" {
		dp = os.Getenv("CONTEXTOS_DB")
	}
	stg := *storage
	if stg == "" && os.Getenv("CONTEXTOS_STORAGE") != "" {
		stg = os.Getenv("CONTEXTOS_STORAGE")
	}

	// Remote SaaS Gateway Client Dispatch
	srvURL := *remoteServer
	if srvURL == "" {
		srvURL = os.Getenv("CONTEXTOS_URL")
	}
	apiKeyVal := *remoteKey
	if apiKeyVal == "" {
		apiKeyVal = os.Getenv("CONTEXTOS_API_KEY")
	}

	if srvURL != "" {
		c := client.New(srvURL, apiKeyVal)
		switch sub {
		case "plan":
			if *task == "" {
				die(fmt.Errorf("-task is required"))
			}
			p, err := c.Plan(*task, *modelName, *budget)
			if err != nil {
				die(err)
			}
			printJSON(p)
			return
		case "remember":
			if strings.TrimSpace(*content) == "" {
				die(fmt.Errorf("-content is required"))
			}
			id, err := c.Remember(*kind, *content, *authority, "repo", 0.9, nil)
			if err != nil {
				die(err)
			}
			printJSON(map[string]any{"ok": true, "id": id})
			return
		case "search", "retrieve":
			if *task == "" {
				die(fmt.Errorf("-task is required"))
			}
			results, err := c.Search(*task, *topK)
			if err != nil {
				die(err)
			}
			printJSON(map[string]any{"ok": true, "results": results})
			return
		case "stats":
			st, err := c.Stats()
			if err != nil {
				die(err)
			}
			printJSON(st)
			return
		case "usage":
			u, err := c.Usage()
			if err != nil {
				die(err)
			}
			printJSON(u)
			return
		case "invoice":
			inv, err := c.Invoice()
			if err != nil {
				die(err)
			}
			printJSON(inv)
			return
		}
	}

	if sub == "hook" {
		raw, e := io.ReadAll(os.Stdin)
		if e != nil {
			die(e)
		}
		out, e := hook.Handle(*agent, *eventType, raw)
		if e != nil {
			die(e)
		}
		// Do not print anything but JSON to stdout: required by supported hooks.
		fmt.Fprintln(os.Stdout, string(out))
		return
	}
	if sub == "ui" || sub == "dashboard" {
		rp, _ := filepath.Abs(*repo)
		if dp == "" {
			dp = server.DefaultDBPath()
		}
		s, e := server.NewWithOptions(dp, rp, server.Options{
			StorageType: stg,
			AutoPrune:   *autoPrune,
		})
		if e != nil {
			die(e)
		}
		defer s.Close()
		fmt.Printf("ContextOS Dashboard starting on http://localhost:%d\n", *port)
		if err := ui.StartServer(s, rp, *port); err != nil {
			die(err)
		}
		return
	}
	if sub == "doctor" {
		rp, _ := filepath.Abs(*repo)
		if dp == "" {
			dp = server.DefaultDBPath()
		}
		rep := doctor.RunDiagnostics(rp, dp)
		if strings.EqualFold(*format, "json") {
			fmt.Println(doctor.JSON(rep))
		} else {
			fmt.Print(doctor.Format(rep))
		}
		if !rep.Healthy {
			os.Exit(1)
		}
		return
	}
	if sub == "audit" || sub == "audit-admission" {
		rp, _ := filepath.Abs(*repo)
		policy := gitidx.DefaultAdmissionPolicy()
		auditRep, err := gitidx.GenerateAdmissionAuditManifest(rp, policy)
		if err != nil {
			die(err)
		}
		if strings.ToLower(*format) == "json" {
			b, _ := json.MarshalIndent(auditRep, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Println(gitidx.FormatAuditManifest(auditRep))
		}
		return
	}
	if sub == "bench" {
		rp, _ := filepath.Abs(*repo)
		manifestPath := *manifest
		if manifestPath == "" {
			manifestPath = filepath.Join(rp, "benchmarks", "correctness", "manifests", "golden_manifests.json")
			if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
				manifestPath = filepath.Join("benchmarks", "correctness", "manifests", "golden_manifests.json")
			}
		}
		rep, err := correctness_bench.RunCorrectnessSuiteFiltered(rp, manifestPath, *runID, *suite)
		if err != nil {
			die(err)
		}
		if strings.ToLower(*format) == "json" {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Print(rep.FormatMarkdownReport())
		}
		if rep.Verdict != "GREEN" {
			os.Exit(1)
		}
		return
	}
	if sub == "setup" {
		rp, _ := filepath.Abs(*repo)
		if dp == "" {
			dp = server.DefaultDBPath()
		}
		s, e := server.NewWithOptions(dp, rp, server.Options{
			StorageType: stg,
			AutoPrune:   *autoPrune,
		})
		if e != nil {
			die(e)
		}
		if e = s.Index(); e != nil {
			s.Close()
			die(e)
		}
		s.Close()
		bin, _ := os.Executable()
		hookBin := filepath.Join(filepath.Dir(bin), "ctx-hook")
		mcpBin := filepath.Join(filepath.Dir(bin), "contextd")

		installer := agentpkg.NewTransactionalInstaller()
		setupResult := installer.Execute(agentpkg.SetupOptions{
			RepoRoot:   rp,
			RepoName:   filepath.Base(rp),
			HookBinary: hookBin,
			MCPBinary:  mcpBin,
			DryRun:     *dryRun,
			AgentID:    *agent,
		})
		if !setupResult.Success {
			die(fmt.Errorf("setup failed: %s (rollback: %v)", setupResult.Error, setupResult.RollbackOccurred))
		}
		printJSON(map[string]any{
			"ok":         true,
			"repo":       rp,
			"storage":    stg,
			"dry_run":    setupResult.DryRun,
			"installed":  setupResult.Installed,
			"plans":      setupResult.Plans,
			"backup_dir": setupResult.BackupDir,
			"validation": setupResult.Validation,
		})
		return
	}
	if sub == "completion" {
		shell := "bash"
		if len(os.Args) > 2 {
			shell = os.Args[2]
		}
		printCompletion(shell)
		return
	}
	if sub == "uninstall" {
		rp, _ := filepath.Abs(*repo)
		home, _ := os.UserHomeDir()
		remCtx := agentpkg.RemoveContext{
			RepoRoot: rp,
			HomeDir:  home,
		}
		targetAgent := *agent
		removedCount := 0
		for _, a := range agentpkg.List() {
			if targetAgent == "" || strings.EqualFold(a.ID(), targetAgent) {
				if err := a.Remove(remCtx); err != nil {
					fmt.Printf("Error removing %s: %v\n", a.Name(), err)
				} else {
					fmt.Printf("✓ Uninstalled ContextOS integration for %s\n", a.Name())
					removedCount++
				}
			}
		}
		if removedCount == 0 && targetAgent != "" {
			fmt.Printf("No adapter found matching %q\n", targetAgent)
		}
		return
	}
	if sub == "install" {
		a := *agent
		if a == "" {
			die(fmt.Errorf("-agent is required (claude|cursor|codex|gemini|antigravity|all)"))
		}
		rp, _ := filepath.Abs(*repo)
		bin, _ := os.Executable()
		hookBin := filepath.Join(filepath.Dir(bin), "ctx-hook")
		mcpBin := filepath.Join(filepath.Dir(bin), "contextd")
		if strings.EqualFold(a, "all") {
			var results []any
			for _, name := range []string{"claude", "cursor", "codex", "gemini", "antigravity"} {
				res, e := integrations.Install(name, rp, hookBin, mcpBin)
				if e != nil {
					die(e)
				}
				results = append(results, res)
			}
			printJSON(results)
			return
		}
		res, e := integrations.Install(strings.ToLower(a), rp, hookBin, mcpBin)
		if e != nil {
			die(e)
		}
		printJSON(res)
		return
	}
	if sub == "route" {
		if *task == "" {
			die(fmt.Errorf("-task is required"))
		}
		p := router.Recommend(*task, *budget)
		printJSON(p)
		return
	}

	rp, _ := filepath.Abs(*repo)
	if dp == "" {
		dp = server.DefaultDBPath()
	}

	// Subcommand: migrate (transfers data between storage engines)
	if sub == "migrate" {
		dstType := strings.ToLower(*toStorage)
		if dstType == "" {
			die(fmt.Errorf("-to is required (sqlite or file)"))
		}
		srcType := strings.ToLower(*fromStorage)
		if srcType == "" {
			if dstType == "file" {
				srcType = "sqlite"
			} else {
				srcType = "file"
			}
		}
		srcP := *fromPath
		if srcP == "" {
			if srcType == "sqlite" {
				srcP = dp
			} else {
				srcP = filepath.Join(filepath.Dir(dp), "data")
			}
		}
		dstP := *toPath
		if dstP == "" {
			if dstType == "file" {
				dstP = filepath.Join(filepath.Dir(dp), "data")
			} else {
				dstP = dp
			}
		}

		var srcStore, dstStore store.Store
		if srcType == "sqlite" {
			var err error
			srcStore, err = store.NewSQLiteStore(srcP)
			if err != nil {
				die(fmt.Errorf("open source sqlite store %s: %w", srcP, err))
			}
		} else {
			var err error
			srcStore, err = store.NewFileStore(srcP)
			if err != nil {
				die(fmt.Errorf("open source file store %s: %w", srcP, err))
			}
		}
		defer srcStore.Close()

		if dstType == "file" {
			var err error
			dstStore, err = store.NewFileStore(dstP)
			if err != nil {
				die(fmt.Errorf("open destination file store %s: %w", dstP, err))
			}
		} else {
			var err error
			dstStore, err = store.NewSQLiteStore(dstP)
			if err != nil {
				die(fmt.Errorf("open destination sqlite store %s: %w", dstP, err))
			}
		}
		defer dstStore.Close()

		repObj, err := gitidx.Detect(rp)
		if err != nil {
			die(err)
		}

		rep, err := store.Migrate(srcStore, dstStore, repObj)
		if err != nil {
			die(err)
		}
		printJSON(rep)
		return
	}

	s, e := server.NewWithOptions(dp, rp, server.Options{
		StorageType: stg,
		AutoPrune:   *autoPrune,
	})
	if e != nil {
		die(e)
	}
	defer s.Close()

	switch sub {
	case "init", "index":
		if e := s.Index(); e != nil {
			die(e)
		}
		st, e := s.Stats()
		if e != nil {
			die(e)
		}
		printJSON(map[string]any{"ok": true, "stats": st})
	case "remember":
		if strings.TrimSpace(*content) == "" {
			die(fmt.Errorf("-content is required"))
		}
		m, e := s.Remember(*kind, *content, *authority, "repo", "", 0.8, nil)
		if e != nil {
			die(e)
		}
		printJSON(m)
	case "plan":
		if *task == "" {
			die(fmt.Errorf("-task is required"))
		}
		p, e := s.Plan(*task, *modelName, *budget)
		if e != nil {
			die(e)
		}
		if *render {
			fmt.Print(s.RenderPlan(p))
		} else {
			printJSON(p)
		}
	case "resume":
		x, e := s.Resume()
		if e != nil {
			die(e)
		}
		printJSON(x)
	case "handoff":
		if *task == "" || *target == "" {
			die(fmt.Errorf("-task and -target are required"))
		}
		x, e := s.Handoff(*task, *target, *budget)
		if e != nil {
			die(e)
		}
		printJSON(x)
	case "invalidate":
		if *id == "" {
			die(fmt.Errorf("-id is required"))
		}
		if e := s.Invalidate(*id); e != nil {
			die(e)
		}
		printJSON(map[string]any{"ok": true, "id": *id, "status": "invalidated"})
	case "validate", "revalidate":
		if *id == "" {
			die(fmt.Errorf("-id is required"))
		}
		if e := s.Validate(*id); e != nil {
			die(e)
		}
		printJSON(map[string]any{"ok": true, "id": *id, "status": "validated"})
	case "stats":
		x, e := s.Stats()
		if e != nil {
			die(e)
		}
		printJSON(x)
	case "gc":
		rep, err := s.GC(store.PruneOptions{
			RepoID:          s.RepoID,
			CurrentRevision: s.Repo.Revision,
			CacheTTL:        time.Duration(*keepDays) * 24 * time.Hour,
			MaxTraces:       500,
			EventTTL:        time.Duration(*keepDays) * 24 * time.Hour,
			DryRun:          *dryRun,
		})
		if err != nil {
			die(err)
		}
		printJSON(rep)
	case "work":
		if *title == "" {
			die(fmt.Errorf("-title is required"))
		}
		w, e := s.StartWorkItem(*title)
		if e != nil {
			die(e)
		}
		printJSON(w)
	case "session":
		ss, e := s.StartSession(*agent, "")
		if e != nil {
			die(e)
		}
		printJSON(ss)
	case "event":
		if *eventType == "" || *payload == "" {
			die(fmt.Errorf("-event and -payload are required"))
		}
		if e := s.RecordEvent(*sessionID, *eventType, *payload); e != nil {
			die(e)
		}
		printJSON(map[string]any{"ok": true})
	case "sleep":
		opts := sleeptime.DefaultOptions()
		opts.Prewarm = *prewarm
		opts.Optimize = *optimize
		opts.Budget = *budget
		printJSON(sleeptime.RunCycle(s, opts))
	case "playbook":
		pb, err := playbook.Load(s.Repo.Path)
		if err != nil {
			die(err)
		}
		switch strings.ToLower(*action) {
		case "list":
			printJSON(pb.ActiveBullets())
		case "render":
			fmt.Println(pb.Render(*budget))
		case "add", "helpful", "reinforce", "harmful", "penalize":
			opAction := strings.ToLower(*action)
			if opAction == "helpful" {
				opAction = "reinforce"
			} else if opAction == "harmful" {
				opAction = "penalize"
			}
			rep := pb.ApplyDeltas([]playbook.DeltaOp{{
				Action:      opAction,
				ID:          *id,
				Section:     playbook.Section(*section),
				Content:     *content,
				OriginEvent: "user_turn",
				Authority:   "user",
				Revision:    s.Repo.Revision,
			}})
			if err := pb.Save(s.Repo.Path); err != nil {
				die(err)
			}
			printJSON(rep)
		default:
			die(fmt.Errorf("unknown playbook action: %s", *action))
		}
	case "report", "publish":
		rep, err := report.Generate(s)
		if err != nil {
			die(err)
		}
		var content string
		if strings.ToLower(*format) == "json" {
			var err error
			content, err = rep.ToJSON()
			if err != nil {
				die(err)
			}
		} else {
			content = rep.ToMarkdown()
		}

		if *outputFile != "" {
			outPath := *outputFile
			if !filepath.IsAbs(outPath) {
				outPath = filepath.Join(rp, outPath)
			}
			if err := os.WriteFile(outPath, []byte(content), 0644); err != nil {
				die(fmt.Errorf("write report to %s: %w", outPath, err))
			}
			fmt.Printf("Benchmark report successfully published to: %s\n", outPath)
		} else {
			fmt.Println(content)
		}
	case "retrieve":
		if *task == "" {
			die(fmt.Errorf("-task is required"))
		}
		cands, trace, err := s.RetrieveEvidence(context.Background(), *task, *topK)
		if err != nil {
			die(err)
		}
		if strings.ToLower(*format) == "json" {
			type retrieveJSON struct {
				Task       string                         `json:"task"`
				Count      int                            `json:"count"`
				Candidates []retrieval.Candidate          `json:"candidates"`
				Trace      *retrieval.QueryRetrievalTrace `json:"trace,omitempty"`
			}
			res := retrieveJSON{
				Task:       *task,
				Count:      len(cands),
				Candidates: cands,
			}
			if *showTrace {
				res.Trace = trace
			}
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
		} else {
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("# Retrieved Evidence (%d candidates)\n\n", len(cands)))
			sb.WriteString(fmt.Sprintf("**Task:** %s\n\n", *task))
			if len(cands) == 0 {
				sb.WriteString("_No admissible evidence candidates found._\n")
			} else {
				sb.WriteString("| Rank | Score | File Path | Kind | Name |\n| :--- | :--- | :--- | :--- | :--- |\n")
				for i, c := range cands {
					sb.WriteString(fmt.Sprintf("| %d | %.3f | `%s` | %s | `%s` |\n", i+1, c.Score, c.Path, c.Kind, c.Name))
				}
			}
			if *showTrace && trace != nil {
				sb.WriteString("\n## Retrieval Trace & Diagnostics\n\n")
				sb.WriteString(fmt.Sprintf("- Total Evaluated Candidates: %d\n", trace.CandidateCount))
				sb.WriteString(fmt.Sprintf("- Admission Rejections: %d\n", len(trace.AdmissionRejections)))
				sb.WriteString(fmt.Sprintf("- Graph Expansion Nodes: %d\n", len(trace.ExpansionNodes)))
				if len(trace.FinalRankedResults) > 0 {
					sb.WriteString("### Stage Provenance\n\n")
					sb.WriteString("| Rank | Path | Lexical | Semantic | Symbol | Path | Entity | Graph | Final |\n| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n")
					for i, tr := range trace.FinalRankedResults {
						if i >= *topK {
							break
						}
						sb.WriteString(fmt.Sprintf("| %d | `%s` | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f | %.3f |\n",
							i+1, tr.Path, tr.LexicalScore, tr.SemanticScore, tr.SymbolScore, tr.PathScore, tr.EntityScore, tr.GraphScore, tr.FinalScore))
					}
				}
			}
			fmt.Print(sb.String())
		}
	case "dream":
		subCmd := "status"
		if len(args) > 0 {
			subCmd = args[0]
		}
		switch subCmd {
		case "status":
			pol := s.ActivePolicy
			if strings.ToLower(*format) == "json" {
				b, _ := json.MarshalIndent(pol, "", "  ")
				fmt.Println(string(b))
			} else {
				fmt.Println("==========================================================================")
				fmt.Println("               CONTEXTOS DREAM-RSI ACTIVE POLICY PROFILE                  ")
				fmt.Println("==========================================================================")
				fmt.Printf("Policy ID:             %s (v%d)\n", pol.ID, pol.Version)
				fmt.Printf("Description:           %s\n", pol.Description)
				fmt.Printf("Prune Threshold:       %.3f\n", pol.PruneThreshold)
				fmt.Printf("Backtrack Penalty:     %.2f\n", pol.BacktrackPenalty)
				fmt.Printf("RRF Constant:          %.1f\n", pol.RRFConstant)
				fmt.Printf("Min Authority Floor:   %.2f\n", pol.MinAuthorityFloor)
				fmt.Println("--------------------------------------------------------------------------")
				fmt.Println("Scoring Weights:")
				fmt.Printf("  Semantic:     %.2f | Lexical:  %.2f | Graph:     %.2f\n", pol.WeightSemantic, pol.WeightLexical, pol.WeightGraph)
				fmt.Printf("  TaskAffinity: %.2f | Authority:%.2f | Evidence:  %.2f\n", pol.WeightTaskAffinity, pol.WeightAuthority, pol.WeightEvidence)
				fmt.Printf("  Reuse:        %.2f | FreshRisk:%.2f | LenPenalty:%.2f\n", pol.WeightReuse, pol.WeightFreshnessRisk, pol.WeightLengthPenalty)
				fmt.Println("==========================================================================")
			}
		case "reset":
			if err := s.ResetPolicy(); err != nil {
				die(err)
			}
			fmt.Println("✓ Active Dream-RSI exploration policy successfully reset to default baseline.")
		case "optimize":
			fmt.Println("Initiating offline Dreaming cycle over historical replay scenarios...")
			scenarios := buildReplayScenarios(s)
			sim := dreamrsi.NewReplaySimulator(scenarios)
			cfg := dreamrsi.DefaultOptimizerConfig()
			cfg.Generations = 15
			cfg.PopulationSize = 8
			opt := dreamrsi.NewDreamOptimizer(sim, cfg)

			report := opt.Optimize(s.ActivePolicy)
			if report.PromotedToActive {
				if err := s.SavePolicy(report.WinningPolicy); err != nil {
					die(err)
				}
			}

			if strings.ToLower(*format) == "json" {
				b, _ := json.MarshalIndent(report, "", "  ")
				fmt.Println(string(b))
			} else {
				fmt.Println("==========================================================================")
				fmt.Println("            DREAM-RSI OFFLINE OPTIMIZATION CYCLE COMPLETE                 ")
				fmt.Println("==========================================================================")
				fmt.Printf("Duration:              %v\n", report.Duration)
				fmt.Printf("Total Policy Trials:   %d across %d generations\n", report.TotalSimulatedEvals, report.GenerationsRun)
				fmt.Printf("Baseline Success Rate: %.1f%%  -->  Winning Success Rate: %.1f%%\n",
					report.BaselineSuccessRate*100, report.WinningSuccessRate*100)
				fmt.Printf("Baseline Tokens Mean:  %.1f  -->  Winning Tokens Mean: %.1f\n",
					report.BaselineTokensMean, report.WinningTokensMean)
				fmt.Printf("Empirical Token Savings: %.2f%%\n", report.TokenSavingsPct)
				fmt.Printf("Cliff's Delta:         %.3f (%s)\n", report.CliffsDelta, report.CliffsInterpretation)
				fmt.Printf("Permutation P-Value:   %.4f\n", report.PermutationPValue)
				fmt.Printf("Promoted to Active:    %v (Saved to .contextos/dream_policy.json)\n", report.PromotedToActive)
				fmt.Println("==========================================================================")
			}
		default:
			die(fmt.Errorf("unknown dream subcommand: %s (valid: status, optimize, reset)", subCmd))
		}
	default:
		usage()
	}
}

func buildReplayScenarios(s *server.Service) []dreamrsi.SimulationScenario {
	memories, err := s.Store.ListMemories(s.RepoID, 100)
	if err != nil || len(memories) < 2 {
		return defaultReplayScenarios()
	}

	var cands []model.Candidate
	for _, m := range memories {
		tok := m.TokenCost
		if tok <= 0 {
			tok = 50
		}
		cands = append(cands, model.Candidate{
			ID:           m.ID,
			Content:      m.Content,
			Location:     m.Location,
			Tokens:       tok,
			Semantic:     0.8,
			Lexical:      0.7,
			TaskAffinity: 0.8,
			Authority:    m.Confidence,
			Evidence:     1.0,
		})
	}

	return []dreamrsi.SimulationScenario{
		{
			ID:               "scenario-repo-active",
			Task:             "active repository task execution",
			Budget:           s.DefaultBudget,
			Candidates:       cands,
			RequiredEvidence: []string{memories[0].Content},
			BaselineTokens:   s.DefaultBudget,
		},
	}
}

func defaultReplayScenarios() []dreamrsi.SimulationScenario {
	var scenarios []dreamrsi.SimulationScenario
	for i := 0; i < 15; i++ {
		scenarios = append(scenarios, dreamrsi.SimulationScenario{
			ID:     fmt.Sprintf("synth-task-%d", i),
			Task:   fmt.Sprintf("component optimization %d", i),
			Budget: 500,
			Candidates: []model.Candidate{
				{
					ID:           fmt.Sprintf("c-%d-core", i),
					Content:      fmt.Sprintf("CoreDirective_%d", i),
					Tokens:       60,
					Semantic:     0.92,
					Lexical:      0.88,
					TaskAffinity: 0.90,
					Authority:    0.95,
					Evidence:     1.0,
				},
				{
					ID:           fmt.Sprintf("c-%d-marginal", i),
					Content:      fmt.Sprintf("SecondaryHelper_%d", i),
					Tokens:       100,
					Semantic:     0.40,
					Lexical:      0.35,
					TaskAffinity: 0.30,
					Authority:    0.75,
					Evidence:     0.5,
				},
			},
			RequiredEvidence: []string{fmt.Sprintf("CoreDirective_%d", i)},
			BaselineTokens:   400,
		})
	}
	return scenarios
}

func usage() {
	fmt.Println(`ContextOS CLI

Usage:
  ctx <command> [flags]

Commands:
  ctx init|index -repo PATH                             Index repository symbols
  ctx remember   -repo PATH -kind K -content '...'      Persist a memory
  ctx plan       -repo PATH -task '...' -budget 4000    Build context plan
  ctx retrieve   -repo PATH -task '...' [-top 20] [-trace] [-format md|json] Retrieve hybrid evidence candidates
  ctx resume     -repo PATH                             Recover active work state
  ctx handoff    -repo PATH -task '...' -target AGENT   Cross-agent context handoff
  ctx invalidate -repo PATH -id MEMORY_ID               Invalidate stale memory
  ctx playbook   -repo PATH [-action list|add|helpful|harmful|render] Manage evolving ACE playbook
  ctx sleep      -repo PATH [-prewarm] [-optimize]      Run offline sleep-time consolidation
  ctx gc         -repo PATH [-keep-days 30] [-dry-run]  Garbage collect expired cache & traces
  ctx migrate    -to file|sqlite [-from file|sqlite]    Transfer data between storage engines
  ctx work       -repo PATH -title "..."                Start a work item
  ctx session    -repo PATH -agent NAME                 Start an agent session
  ctx event      -repo PATH -event TYPE -payload JSON   Record lifecycle event
  ctx stats      -repo PATH                             Display runtime statistics
  ctx route      -task "..." -budget 4000               Recommend optimal model
  ctx install    -repo PATH -agent NAME                 Install agent hook & MCP
  ctx setup      -repo PATH                             Index + install all integrations
  ctx uninstall  -repo PATH [-agent NAME]               Uninstall agent integrations
  ctx completion [bash|zsh]                             Generate shell completion script
  ctx report     -repo PATH [-format md|json] [-output] Generate evaluation/benchmark report
  ctx publish    -repo PATH [-output FILE]              Publish empirical test results to markdown
  ctx audit      -repo PATH [-format md|json]           Audit admission and exclusion universe
  ctx bench      [correctness|retrieval|mse] [-suite S] [-format F] Run correctness benchmark
  ctx ui         -repo PATH [-port 8765]                Launch real-time web UI dashboard

Storage & Feature Flags:
  -storage sqlite|file   Choose storage engine (default: sqlite, or file for zero-DB)
  -auto-prune            Opt-in automatic pruning during context planning (default: false)
  -db PATH               Custom database or storage data path`)
}

func printCompletion(shell string) {
	switch strings.ToLower(shell) {
	case "zsh":
		fmt.Println(`#compdef ctx

_ctx() {
    local -a commands
    commands=(
        'init:Index repository symbols'
        'index:Index repository symbols'
        'remember:Persist a memory'
        'plan:Build context plan'
        'retrieve:Retrieve hybrid evidence candidates'
        'resume:Recover active work state'
        'handoff:Cross-agent context handoff'
        'invalidate:Invalidate stale memory'
        'playbook:Manage evolving ACE playbook'
        'sleep:Run offline sleep-time consolidation'
        'gc:Garbage collect expired cache and traces'
        'migrate:Transfer data between storage engines'
        'work:Start a work item'
        'session:Start an agent session'
        'event:Record lifecycle event'
        'stats:Display runtime statistics'
        'route:Recommend optimal model'
        'install:Install agent hook & MCP'
        'setup:Index + install all integrations'
        'uninstall:Uninstall agent integrations'
        'doctor:Run diagnostics'
        'completion:Generate shell autocompletion script'
        'report:Generate evaluation/benchmark report'
        'publish:Publish empirical test results to markdown'
        'audit:Audit admission and exclusion universe'
        'bench:Run correctness benchmark'
        'ui:Launch real-time web UI dashboard'
    )
    _describe -t commands 'ctx command' commands
}
_ctx "$@"`)
	default: // bash
		fmt.Println(`_ctx_completion() {
    local cur prev opts
    COMPREPLY=()
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"
    opts="init index remember plan retrieve resume handoff invalidate playbook sleep gc migrate work session event stats route install setup uninstall doctor completion report publish audit bench ui dashboard"

    if [[ ${COMP_CWORD} -eq 1 ]] ; then
        COMPREPLY=( $(compgen -W "${opts}" -- ${cur}) )
        return 0
    fi
}
complete -F _ctx_completion ctx`)
	}
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func die(e error) {
	fmt.Fprintln(os.Stderr, "contextos:", e)
	os.Exit(1)
}
