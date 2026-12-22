package sleeptime

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"contextos/internal/server"
)

func runGit(dir string, args ...string) error {
	c := exec.Command("git", args...)
	c.Dir = dir
	return c.Run()
}

func TestSleepTimeHarvestsTracesAndPrewarms(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := runGit(root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc HandleAuth() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "add", "."); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "commit", "-qm", "init"); err != nil {
		t.Fatal(err)
	}

	s, err := server.NewWithOptions(dataDir, root, server.Options{StorageType: "file"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.Index(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartWorkItem("HandleAuth review"); err != nil {
		t.Fatal(err)
	}
	sess, err := s.StartSession("codex", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.RecordEvent(sess.ID, "user_turn", "Must not bypass HMAC checks in auth middleware.")
	_, _ = s.Plan("HandleAuth", "", 1000)
	_, _ = s.Plan("main.go", "", 1000)

	rep := RunCycle(s, Options{MaxEvents: 20, MaxTraces: 20, Prewarm: true, Optimize: true, MaxPrewarm: 2, Budget: 1000})
	if rep.EventsReviewed == 0 {
		t.Fatalf("expected events reviewed > 0, got %+v", rep)
	}
	if rep.ScenariosFound < 2 {
		t.Fatalf("expected harvested trace scenarios >= 2, got %+v", rep)
	}
	if !rep.PolicyOptimized {
		t.Fatalf("expected dream-rsi optimization to run on real scenarios, got %+v", rep)
	}
	if len(rep.PrewarmedTasks) == 0 {
		t.Fatalf("expected prewarmed tasks, got %+v", rep)
	}
	// Verify the active work item is now a cache hit.
	p, err := s.Plan("HandleAuth review", "", 1000)
	if err != nil || !p.CacheHit {
		t.Fatalf("expected prewarmed work item cache hit, got hit=%v err=%v", p.CacheHit, err)
	}
}
