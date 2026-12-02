package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControllerReturnsMissingSummaryAssessmentDiagnosticToNextAnalysis(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`, pr.URL,
		`{"findings":[{"id":"F1","title":"Known summary defect","status":"open","announced":true}]}`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_OMIT_FINDING_ASSESSMENTS", "1")
	ctx := context.Background()
	rejected := ProcessAttempt(ctx, cfg, store, pr)
	if rejected.Success || rejected.ErrorCode != "receipt_invalid" ||
		!strings.Contains(rejected.ErrorMessage, "missing an assessment for open finding F1") {
		t.Fatalf("missing summary assessment = %+v, want receipt_invalid identifying F1", rejected)
	}
	if posts := readTestCounter(filepath.Join(temp, "published.posts")); posts != 0 {
		t.Errorf("review posts after missing assessment = %d, want 0", posts)
	}
	if err := store.Finish(ctx, rejected); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_OMIT_FINDING_ASSESSMENTS", "")
	result := ProcessAttempt(ctx, cfg, store, pr)
	if !result.Success {
		t.Fatalf("corrected summary reassessment = %+v, want success", result)
	}
	instruction, err := os.ReadFile(filepath.Join(temp, "codex-calls.instruction"))
	if err != nil || !strings.Contains(string(instruction), rejected.ErrorMessage) {
		t.Errorf("next analysis instruction = %s, %v; want validation diagnostic %q", instruction, err, rejected.ErrorMessage)
	}
	if posts := readTestCounter(filepath.Join(temp, "published.posts")); posts != 1 {
		t.Errorf("review posts after corrected assessment = %d, want 1", posts)
	}
}
