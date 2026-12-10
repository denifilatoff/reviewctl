package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFindingPassExcludesTransferredFindingAfterThreadReopens(t *testing.T) {
	for _, test := range []struct {
		name        string
		assessments []FindingAssessment
		wantError   string
	}{
		{"transferred finding omitted", []FindingAssessment{{KnownID: "F2", Status: findingOpen, Reason: "Independent defect remains."}}, ""},
		{"transferred finding reassessed", []FindingAssessment{
			{KnownID: "F1", Status: findingOpen, Reason: "Transferred defect remains."},
			{KnownID: "F2", Status: findingOpen, Reason: "Independent defect remains."},
		}, "receipt_invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openTestStore(t)
			ctx := context.Background()
			attempt := findingTestAttempt(t, 2, 1, "later-head")
			marker := reviewMarker(attempt.PullRequest, "historic", "digest")
			threads := []githubReviewThread{
				{ID: "moved", Comments: []githubReviewComment{{DatabaseID: 1, Author: "reviewer", Body: "Transferred defect", ReviewBody: marker}}},
				{ID: "remaining", Comments: []githubReviewComment{{DatabaseID: 2, Author: "reviewer", Body: "Independent defect", ReviewBody: marker}}},
			}
			if _, err := store.prepareFindingPass(ctx, attempt, threads, "reviewer"); err != nil {
				t.Fatal(err)
			}
			if err := store.saveIssueTransfer(ctx, attempt.PullRequest, "moved", findingIssueTransfer{
				Number: 42, URL: "https://github.com/acme/service/issues/42", Completed: true,
			}); err != nil {
				t.Fatal(err)
			}
			input, err := store.prepareFindingPass(ctx, attempt, threads, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(t.TempDir(), "review.json")
			writeFindingTestReport(t, report, attempt, `[]`, `[]`)
			draft := findingTestDraft(test.assessments...)
			err = store.recordFindingPass(ctx, attempt, input, report, &draft)
			var coded *codedError
			code := ""
			if err != nil {
				if !errors.As(err, &coded) {
					t.Fatalf("recordFindingPass() error=%v; want coded error", err)
				}
				code = coded.code
			}
			if code != test.wantError {
				t.Errorf("recordFindingPass() error=%v, code=%q; want %q", err, code, test.wantError)
			}
		})
	}
}

func TestFindingPassSnapshotIncludesPublishedDiscussionHistory(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	attempt := findingTestAttempt(t, 2, 1, "current")
	if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`, attempt.URL,
		`{"findings":[{"id":"F1","title":"Inline defect","status":"open","announced":true,"thread":{"id":"owned","url":"https://github.com/acme/service/pull/7#discussion_r41"}},
		{"id":"F2","title":"Summary defect","status":"open","announced":true},{"id":"F3","title":"Unsent defect","status":"open"}]}`); err != nil {
		t.Fatal(err)
	}
	threads := []githubReviewThread{
		{ID: "owned", Comments: []githubReviewComment{
			{DatabaseID: 41, Author: "reviewer", Body: "**F1** Inline defect."},
			{DatabaseID: 42, Author: "author", Body: "The new guard rejects that input.", ReplyToID: 41},
		}},
		{ID: "unrelated", Comments: []githubReviewComment{{DatabaseID: 43, Author: "other", Body: "Another review."}}},
	}
	input, err := store.prepareFindingPass(ctx, attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "findings.json")
	if _, err := input.instruction(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Registry    findingRegistry
		Discussions map[string][]findingDiscussionComment
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	want := map[string][]findingDiscussionComment{
		"https://github.com/acme/service/pull/7#discussion_r41": {
			{Author: "reviewer", Body: "**F1** Inline defect."},
			{Author: "author", Body: "The new guard rejects that input."},
		},
	}
	if !reflect.DeepEqual(snapshot.Discussions, want) {
		t.Errorf("snapshot discussions = %+v, want %+v", snapshot.Discussions, want)
	}
	if got := snapshot.Registry.byID("F2"); got == nil || !got.Announced || got.Thread != nil {
		t.Errorf("summary publication = %+v, want announced finding without a thread", got)
	}
	if got := snapshot.Registry.byID("F3"); got == nil || got.Announced || got.Thread != nil {
		t.Errorf("unsent publication = %+v, want unannounced finding without a thread", got)
	}
}

func TestFindingPassReusesAllocatedIDsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.db.Close() }()
	attempt := findingTestAttempt(t, 1, 1, "first")
	report := filepath.Join(t.TempDir(), "review.json")
	writeFindingTestReport(t, report, attempt, `[{"id":"F12","title":"Missing destination check"}]`, `[]`)
	firstInput, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	draft := findingTestDraft(FindingAssessment{ReportID: "F12", Status: findingOpen, Reason: "Writes can escape the destination."})
	if err := store.recordFindingPass(ctx, attempt, firstInput, report, &draft); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(report); err != nil {
		t.Fatal(err)
	}
	var recovered ReviewDraft
	if err := store.recordFindingPass(ctx, attempt, FindingPass{}, report, &recovered); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recovered.Body, "- F1 Missing destination check") {
		t.Errorf("recovered short result = %q, want the first allocated finding F1", recovered.Body)
	}
	attempt.Pass, attempt.HeadSHA = 2, "second"
	input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	writeFindingTestReport(t, report, attempt,
		`[{"id":"F1","title":"Incorrect path join"},{"id":"F9","title":"Missing destination check"}]`,
		`[{"thread_url":"https://example.test/pr","status":"fix_not_accepted","reason":"Still reachable","finding_id":"F9"}]`)
	draft = findingTestDraft(
		FindingAssessment{ReportID: "F1", Status: findingOpen, Reason: "The new base path is ignored."},
		FindingAssessment{KnownID: "F1", ReportID: "F9", Status: findingOpen, Reason: "Writes can escape the destination."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Findings []struct{ ID, Title string }
		Previous []struct {
			ID string `json:"finding_id"`
		} `json:"previous_findings"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Findings) != 2 || saved.Findings[0].ID != "F2" || saved.Findings[1].ID != "F1" {
		t.Errorf("saved findings = %+v, want F2 for the new defect and F1 for the known defect", saved.Findings)
	}
	if len(saved.Previous) != 1 || saved.Previous[0].ID != "F1" {
		t.Errorf("previous finding references = %+v, want F1", saved.Previous)
	}
}

func TestFindingPublicationRespectsOriginPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, findings string
		wantPublished  bool
		wantIDs        []string
	}{
		{"legacy", `[{"id":"F1","title":"Earlier defect"},{"id":"F9","title":"Current defect"}]`, true, []string{"F1", "F2"}},
		{"change", `[{"id":"F1","title":"Earlier defect","origin":"change"},{"id":"F9","title":"Current defect"}]`, true, []string{"F1", "F2"}},
		{"stack", `[{"id":"F1","title":"Earlier defect","origin":"stack"},{"id":"F9","title":"Current defect"}]`, false, []string{"F2"}},
		{"extend scope", `[{"id":"F1","title":"Earlier defect","origin":"preexisting","disposition":"extend_scope"},{"id":"F9","title":"Current defect"}]`, true, []string{"F1", "F2"}},
		{"extend scope with issue", `[{"id":"F1","title":"Earlier defect","origin":"preexisting","disposition":"extend_scope","follow_up_url":"https://github.com/acme/service/issues/42"},{"id":"F9","title":"Current defect"}]`, true, []string{"F1", "F2"}},
		{"untracked follow-up", `[{"id":"F1","title":"Earlier defect","origin":"preexisting","disposition":"follow_up"},{"id":"F9","title":"Current defect"}]`, false, []string{"F2"}},
		{"tracked follow-up", `[{"id":"F1","title":"Earlier defect","origin":"preexisting","disposition":"follow_up","follow_up_url":"https://github.com/acme/service/issues/42"},{"id":"F9","title":"Current defect"}]`, true, []string{"F1", "F2"}},
	} {
		for _, destination := range []struct {
			name   string
			inline bool
		}{{"summary", false}, {"inline", true}} {
			t.Run(tc.name+"/"+destination.name, func(t *testing.T) {
				ctx := context.Background()
				store := openTestStore(t)
				attempt := findingTestAttempt(t, 1, 1, "current")
				input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(t.TempDir(), "review.json")
				writeFindingTestReport(t, path, attempt, tc.findings, `[]`)
				draft := findingTestDraft(
					FindingAssessment{ReportID: "F1", Status: findingOpen, Reason: "Earlier defect remains."},
					FindingAssessment{ReportID: "F9", Status: findingOpen, Reason: "Current defect remains."},
				)
				if destination.inline {
					draft.Comments = []ReviewComment{{Body: "Earlier defect."}, {Body: "Current defect."}}
					draft.FindingAssessments[0].Comment, draft.FindingAssessments[1].Comment = 1, 2
				}
				if err := store.recordFindingPass(ctx, attempt, input, path, &draft); err != nil {
					t.Fatal(err)
				}
				published := draft.Body
				for _, comment := range draft.Comments {
					published += "\n" + comment.Body
				}
				if got := strings.Contains(published, "Earlier defect"); got != tc.wantPublished {
					t.Errorf("earlier finding published = %t, want %t; publication=%q", got, tc.wantPublished, published)
				}
				if !strings.Contains(published, "Current defect") {
					t.Errorf("publication = %q, want independent current defect", published)
				}
				if !reflect.DeepEqual(draft.FindingPublication.Announced, tc.wantIDs) {
					t.Errorf("announced IDs = %v, want %v", draft.FindingPublication.Announced, tc.wantIDs)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var saved struct{ Findings []struct{ ID, Title string } }
				if err := json.Unmarshal(raw, &saved); err != nil {
					t.Fatal(err)
				}
				if len(saved.Findings) != 2 || saved.Findings[0].ID != "F1" || saved.Findings[1].ID != "F2" {
					t.Errorf("saved findings = %+v, want both diagnostic records with IDs F1 and F2", saved.Findings)
				}
			})
		}
	}
}

func TestFindingPassTracksExcludedFindingsUntilReadmitted(t *testing.T) {
	for _, tc := range []struct{ name, findings, readmitted string }{
		{"stack to change", `[{"id":"F1","title":"Earlier defect","origin":"stack"},{"id":"F9","title":"Current defect"}]`, `[{"id":"F8","title":"Earlier defect","origin":"change"}]`},
		{"follow-up becomes tracked", `[{"id":"F1","title":"Earlier defect","origin":"preexisting","disposition":"follow_up"},{"id":"F9","title":"Current defect"}]`, `[{"id":"F8","title":"Earlier defect","origin":"preexisting","disposition":"follow_up","follow_up_url":"https://github.com/acme/service/issues/42"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openTestStore(t)
			attempt := findingTestAttempt(t, 1, 1, "current")
			input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "review.json")
			writeFindingTestReport(t, path, attempt, tc.findings, `[]`)
			draft := findingTestDraft(
				FindingAssessment{ReportID: "F1", Status: findingOpen, Reason: "Earlier defect remains."},
				FindingAssessment{ReportID: "F9", Status: findingOpen, Reason: "Current defect remains."},
			)
			if err := store.recordFindingPass(ctx, attempt, input, path, &draft); err != nil {
				t.Fatal(err)
			}
			if err := store.recordFindingPublication(ctx, Publication{Attempt: attempt, Draft: draft, Login: "reviewer"}, attempt, nil); err != nil {
				t.Fatal(err)
			}
			attempt.Pass++
			input, err = store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			writeFindingTestReport(t, path, attempt, `[]`, `[]`)
			draft = findingTestDraft(FindingAssessment{KnownID: "F2", Status: findingOpen, Reason: "Current defect remains."})
			if err := store.recordFindingPass(ctx, attempt, input, path, &draft); err != nil {
				t.Fatalf("recordFindingPass(excluded finding omitted) = %v, want success", err)
			}
			attempt.Pass++
			input, err = store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			writeFindingTestReport(t, path, attempt, tc.readmitted, `[]`)
			draft = findingTestDraft(
				FindingAssessment{KnownID: "F1", ReportID: "F8", Status: findingOpen, Comment: 1, Reason: "Earlier defect is now eligible."},
				FindingAssessment{KnownID: "F2", Status: findingOpen, Reason: "Current defect remains."},
			)
			draft.Comments = []ReviewComment{{Body: "Earlier defect."}}
			if err := store.recordFindingPass(ctx, attempt, input, path, &draft); err != nil {
				t.Fatal(err)
			}
			if got, want := draft.FindingPublication.Announced, []string{"F1"}; !reflect.DeepEqual(got, want) {
				t.Errorf("readmitted announcements = %v, want %v", got, want)
			}
			if len(draft.Comments) != 1 || !strings.Contains(draft.Comments[0].Body, "**F1** Earlier defect.") {
				t.Errorf("readmitted comments = %+v, want earlier finding at stable ID F1", draft.Comments)
			}
		})
	}
}

func TestFindingPassReconcilesCurrentFamilyReferences(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	attempt := findingTestAttempt(t, 2, 1, "current")
	if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`,
		attempt.URL, `{"findings":[{"id":"F1","title":"Known defect","status":"open"}]}`); err != nil {
		t.Fatal(err)
	}
	input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "review.json")
	if err := os.WriteFile(report, []byte(`{
		"schema_version":1,"target":{"platform":"github","url":"https://github.com/acme/service/pull/7"},
		"revision":{"head":"current"},"result":"approve",
		"findings":[{"id":"F1","title":"New defect","family":"paths"},{"id":"F9","title":"Known defect","family":"paths"}],
		"families":[{"id":"paths","property":"Paths stay under the destination.","sites":["copy"],"recurring":true,"rounds":[
			{"head":"old","members":["F1"],"root_cause":"F1"},
			{"head":"current","members":["F1"],"root_cause":"F1"},
			{"head":"current","members":["F1","F9"],"root_cause":"F1","fixes":[{"finding_id":"F1","shape":"adds_case"}]}
		]},{"id":"closed","rounds":[{"head":"current","members":["F1"],"root_cause":"F1"}]}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	draft := findingTestDraft(
		FindingAssessment{ReportID: "F1", Status: findingOpen, Reason: "New path escapes the destination."},
		FindingAssessment{KnownID: "F1", ReportID: "F9", Status: findingOpen, Reason: "Original path still escapes."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct{ Families json.RawMessage }
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(saved.Families, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`[{
		"id":"paths","property":"Paths stay under the destination.","sites":["copy"],"recurring":true,"rounds":[
			{"head":"old","members":["F1"],"root_cause":"F1"},
			{"head":"current","members":["F1"],"root_cause":"F1"},
			{"head":"current","members":["F2","F1"],"root_cause":"F2","fixes":[{"finding_id":"F1","shape":"adds_case"}]}
		]
	},{"id":"closed","rounds":[{"head":"current","members":["F1"],"root_cause":"F1"}]}]`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("saved families = %s, want %+v", saved.Families, want)
	}
}

func TestFindingPassReconcilesUnsweptFamilyMembers(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	attempt := findingTestAttempt(t, 2, 1, "current")
	if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`,
		attempt.URL, `{"findings":[{"id":"F1","title":"Known defect","status":"open"}]}`); err != nil {
		t.Fatal(err)
	}
	input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "review.json")
	if err := os.WriteFile(path, []byte(`{
		"schema_version":1,"target":{"platform":"github","url":"https://github.com/acme/service/pull/7"},
		"revision":{"head":"current"},"result":"approve",
		"findings":[{"id":"F1","title":"New defect","family":"paths"},{"id":"F9","title":"Known defect","family":"paths"}],
		"families":[{"id":"paths","property":"Paths stay under the destination.","sites":["copy"],"recurring":false,
		"rounds":[{"head":"current","members":["F1","F9"]}]}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	draft := findingTestDraft(
		FindingAssessment{ReportID: "F1", Status: findingOpen, Reason: "New path escapes the destination."},
		FindingAssessment{KnownID: "F1", ReportID: "F9", Status: findingOpen, Reason: "Original path still escapes."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, path, &draft); err != nil {
		t.Fatalf("recordFindingPass(unswept family) = %v, want success", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Families []struct {
			Rounds []struct {
				Members   []string
				RootCause json.RawMessage `json:"root_cause"`
			}
		}
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Families) != 1 || len(saved.Families[0].Rounds) != 1 {
		t.Fatalf("saved families = %+v, want one current round", saved.Families)
	}
	round := saved.Families[0].Rounds[0]
	if got, want := round.Members, []string{"F2", "F1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unswept members = %v, want %v", got, want)
	}
	if len(round.RootCause) != 0 {
		t.Errorf("unswept root_cause = %s, want absent field", round.RootCause)
	}
}

func TestFindingReassessmentPublishesOnlyUnannouncedComments(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		wantInline  []string
	}{
		{"summary finding", `{"id":"F1","title":"Known defect","status":"open","announced":true}`, []string{"F2"}},
		{"thread finding", `{"id":"F1","title":"Known defect","status":"open","announced":true,"thread":{"id":"owned"}}`, []string{"F2"}},
		{"unpublished finding", `{"id":"F1","title":"Known defect","status":"open"}`, []string{"F1", "F2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			attempt := findingTestAttempt(t, 2, 1, "updated-head")
			if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`,
				attempt.URL, `{"findings":[`+tc.state+`]}`); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(t.TempDir(), "review.json")
			writeFindingTestReport(t, report, attempt,
				`[{"id":"F7","title":"Known defect"},{"id":"F9","title":"Independent defect"}]`, `[]`)
			draft := findingTestDraft(
				FindingAssessment{KnownID: "F1", ReportID: "F7", Status: findingOpen, Reason: "The fix still misses empty input.", Comment: 1},
				FindingAssessment{ReportID: "F9", Status: findingOpen, Reason: "The destination is unchecked.", Comment: 2},
			)
			draft.Comments = []ReviewComment{
				{Path: "main.go", Line: 12, Side: "RIGHT", Body: "Known defect."},
				{Path: "main.go", Line: 20, Side: "RIGHT", Body: "Independent defect."},
			}
			if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
				t.Fatalf("recordFindingPass(%s) = %v, want a publishable reassessment", tc.name, err)
			}
			if !reflect.DeepEqual(draft.FindingPublication.Inline, tc.wantInline) {
				t.Errorf("inline finding IDs = %v, want %v", draft.FindingPublication.Inline, tc.wantInline)
			}
			wantComments := []ReviewComment{{Path: "main.go", Line: 20, Side: "RIGHT",
				Body: "**F2** Independent defect.\n\n<!-- reviewctl:finding:F2 -->"}}
			if len(tc.wantInline) == 2 {
				wantComments = append([]ReviewComment{{Path: "main.go", Line: 12, Side: "RIGHT",
					Body: "**F1** Known defect.\n\n<!-- reviewctl:finding:F1 -->"}}, wantComments...)
			}
			if !reflect.DeepEqual(draft.Comments, wantComments) {
				t.Errorf("published comments = %+v, want %+v", draft.Comments, wantComments)
			}
			updated, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			known := updated.Registry.byID("F1")
			if len(updated.Registry.Findings) != 2 || known == nil || known.VerifiedSHA != "updated-head" ||
				known.Reason != "The fix still misses empty input." || known.Status != findingOpen {
				t.Errorf("persisted findings = %+v, want F1 reassessed and independent F2 allocated", updated.Registry.Findings)
			}
		})
	}
}

func TestAnnouncedFindingStillRejectsInvalidCommentAssignments(t *testing.T) {
	for _, tc := range []struct {
		name, status, body       string
		knownComment, newComment int
		commentCount             int
	}{
		{"negative index", findingOpen, "Known defect.", -1, 2, 2},
		{"index past comments", findingOpen, "Known defect.", 3, 2, 2},
		{"reused index", findingOpen, "Known defect.", 1, 1, 1},
		{"settled finding", findingFixed, "Known defect.", 1, 2, 2},
		{"controller marker", findingOpen, "Known defect. <!-- reviewctl:finding:F1 -->", 1, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			attempt := findingTestAttempt(t, 2, 1, "head")
			if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`, attempt.URL,
				`{"findings":[{"id":"F1","title":"Known defect","status":"open","announced":true}]}`); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			input, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(t.TempDir(), "review.json")
			writeFindingTestReport(t, report, attempt, `[{"id":"F7","title":"Independent defect"}]`, `[]`)
			draft := findingTestDraft(
				FindingAssessment{KnownID: "F1", Status: tc.status, Reason: "Checked the attempted fix.", Comment: tc.knownComment},
				FindingAssessment{ReportID: "F7", Status: findingOpen, Reason: "The destination is unchecked.", Comment: tc.newComment},
			)
			draft.Comments = []ReviewComment{{Body: tc.body}, {Body: "Independent defect."}}
			draft.Comments = draft.Comments[:tc.commentCount]
			err = store.recordFindingPass(ctx, attempt, input, report, &draft)
			var invalid *codedError
			if !errors.As(err, &invalid) || invalid.code != "receipt_invalid" {
				t.Errorf("recordFindingPass(%s) = %v, want receipt_invalid", tc.name, err)
			}
			var saved int
			if err := store.db.QueryRow(`SELECT count(*) FROM finding_passes`).Scan(&saved); err != nil || saved != 0 {
				t.Errorf("saved passes after invalid reassessment = %d, %v; want 0", saved, err)
			}
			updated, err := store.prepareFindingPass(ctx, attempt, nil, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			known := updated.Registry.byID("F1")
			if len(updated.Registry.Findings) != 1 || known == nil || known.Status != findingOpen || known.VerifiedSHA != "" {
				t.Errorf("registry after invalid reassessment = %+v, want the original unassessed F1", updated.Registry.Findings)
			}
		})
	}
}

func TestLegacyFindingsMigrateOnlyManagedOpenThreads(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	attempt := findingTestAttempt(t, 1, 1, "first")
	legacy := reviewMarker(attempt.PullRequest, "historic", "digest")
	threads := []githubReviewThread{
		{ID: "managed-closed", IsResolved: true, ResolvedBy: "author", Comments: []githubReviewComment{
			{DatabaseID: 42, Author: "reviewer", Body: "Old defect", ReviewBody: legacy},
		}},
		{ID: "managed-open", Comments: []githubReviewComment{
			{DatabaseID: 21, Author: "reviewer", Body: "Open defect", ReviewBody: legacy},
		}},
		{ID: "handwritten", Comments: []githubReviewComment{{DatabaseID: 66, Author: "reviewer", Body: "Manual review"}}},
	}
	input, err := store.prepareFindingPass(ctx, attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if got := input.Registry.byID("F1"); len(input.Registry.Findings) != 1 || got == nil ||
		got.Thread.URL != attempt.URL+"#discussion_r21" {
		t.Errorf("migrated open findings = %+v, want F1 linked to discussion_r21", input.Registry.Findings)
	}
	report := filepath.Join(t.TempDir(), "review.json")
	writeFindingTestReport(t, report, attempt, `[{"id":"F1","title":"Old defect returned"}]`, `[]`)
	draft := findingTestDraft(
		FindingAssessment{KnownID: "F1", Status: findingOpen, Reason: "The route remains available."},
		FindingAssessment{LegacyThreadID: "managed-closed", ReportID: "F1", Status: findingRegression, Reason: "An equivalent route returned."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err == nil {
		t.Fatal("accepted a new finding for a closed legacy thread")
	}
}

func TestFindingSnapshotIncludesDeclinedDiscussionContext(t *testing.T) {
	store := openTestStore(t)
	attempt := findingTestAttempt(t, 1, 1, "head")
	marker := reviewMarker(attempt.PullRequest, "historic", "digest")
	threads := []githubReviewThread{
		{ID: "legacy", IsResolved: true, ResolvedBy: "author", Comments: []githubReviewComment{
			{DatabaseID: 11, Author: "reviewer", Body: "Support first-install dry runs.", ReviewBody: marker},
			{DatabaseID: 12, Author: "author", Body: "First-install dry runs are outside this PR's scope."},
		}},
		{ID: "unregistered-marker", IsResolved: true, Comments: []githubReviewComment{
			{DatabaseID: 21, Author: "reviewer", Body: "Check mirror redirects.\n\n" + findingMarker("F8"), ReviewBody: marker},
		}},
		{ID: "other-reviewer", IsResolved: true, ResolvedBy: "author", Comments: []githubReviewComment{
			{DatabaseID: 31, Author: "teammate", Body: "Support multiple networks."},
			{DatabaseID: 32, Author: "author", Body: "Only single-network callers are supported."},
		}},
		{ID: "manual", IsResolved: true, Comments: []githubReviewComment{
			{DatabaseID: 41, Author: "reviewer", Body: "Rename this option."},
		}},
		{ID: "open", Comments: []githubReviewComment{
			{DatabaseID: 51, Author: "reviewer", Body: "Unrelated open defect.", ReviewBody: marker},
		}},
		{ID: "empty", IsResolved: true},
	}
	input, err := store.prepareFindingPass(context.Background(), attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "findings.json")
	if _, err := input.instruction(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		DeclinedDiscussions map[string][]map[string]string `json:"declined_discussions"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	want := map[string][]map[string]string{
		attempt.URL + "#discussion_r11": {
			{"author": "reviewer", "body": "Support first-install dry runs."},
			{"author": "author", "body": "First-install dry runs are outside this PR's scope."},
		},
		attempt.URL + "#discussion_r21": {
			{"author": "reviewer", "body": "Check mirror redirects.\n\n" + findingMarker("F8")},
		},
		attempt.URL + "#discussion_r31": {
			{"author": "teammate", "body": "Support multiple networks."},
			{"author": "author", "body": "Only single-network callers are supported."},
		},
		attempt.URL + "#discussion_r41": {{"author": "reviewer", "body": "Rename this option."}},
	}
	if !reflect.DeepEqual(snapshot.DeclinedDiscussions, want) {
		t.Errorf("serialized declined discussions = %#v, want %#v", snapshot.DeclinedDiscussions, want)
	}
}

func TestFindingThreadDecisionsPreserveHumanClosureAndReopenControllerClosure(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	attempt := findingTestAttempt(t, 1, 1, "verified-fix")
	marker := reviewMarker(attempt.PullRequest, "historic", "digest")
	threads := []githubReviewThread{
		{ID: "controller", Comments: []githubReviewComment{{DatabaseID: 11, Author: "reviewer", Body: "First issue", ReviewBody: marker}}},
		{ID: "human", Comments: []githubReviewComment{{DatabaseID: 22, Author: "reviewer", Body: "Second issue", ReviewBody: marker}}},
	}
	report := filepath.Join(t.TempDir(), "review.json")
	writeFindingTestReport(t, report, attempt, `[]`, `[]`)
	input, err := store.prepareFindingPass(ctx, attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	draft := findingTestDraft(
		FindingAssessment{KnownID: "F1", Status: findingFixed, Reason: "The first path checks its input."},
		FindingAssessment{KnownID: "F2", Status: findingOpen, Reason: "The second path remains reachable."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
		t.Fatal(err)
	}
	if len(draft.Discussions) != 1 || draft.Discussions[0].VerifiedSHA != "verified-fix" ||
		draft.Discussions[0].Action != "resolved" || draft.Discussions[0].Body != "" {
		t.Fatalf("fixed actions = %+v, want silent resolution with the original verification SHA", draft.Discussions)
	}
	threads[0].IsResolved, threads[0].ResolvedBy = true, "reviewer"
	threads[1].IsResolved, threads[1].ResolvedBy = true, "author"
	published := Publication{Attempt: attempt, Draft: draft, Login: "reviewer"}
	published.Attempt.HeadSHA = "later-publication-head"
	result := attempt
	result.DiscussionOutcomes = []DiscussionOutcome{{ThreadID: "controller", Action: "resolved"}}
	if err := store.recordFindingPublication(ctx, published, result, threads); err != nil {
		t.Fatal(err)
	}
	attempt.RoundID, attempt.HeadSHA = 2, "regression"
	input, err = store.prepareFindingPass(ctx, attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if closure := input.Registry.byID("F1").Thread; !closure.ClosedByController || closure.ClosureVerifiedSHA != "verified-fix" {
		t.Errorf("controller closure = %+v, want the verified fix SHA", closure)
	}
	wantDeclined := map[string][]findingDiscussionComment{
		attempt.URL + "#discussion_r22": {{Author: "reviewer", Body: "Second issue"}},
	}
	if !reflect.DeepEqual(input.DeclinedDiscussions, wantDeclined) {
		t.Errorf("declined discussions = %#v, want only the human closure %#v", input.DeclinedDiscussions, wantDeclined)
	}
	writeFindingTestReport(t, report, attempt, `[]`, `[]`)
	draft = findingTestDraft(
		FindingAssessment{KnownID: "F1", Status: findingRegression, Reason: "The first input check was removed."},
		FindingAssessment{KnownID: "F2", Status: findingRegression, Reason: "The second input check was removed.", EvidenceKey: "second-input-removed"},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err == nil {
		t.Fatal("accepted reassessment of a manually resolved finding")
	}
	draft.FindingAssessments = draft.FindingAssessments[:1]
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
		t.Fatal(err)
	}
	if got := draft.Discussions; len(got) != 1 || got[0].ThreadID != "controller" || got[0].Action != "open_with_reply" ||
		got[0].ExpectedResolver != "reviewer" || got[0].VerifiedSHA != "regression" {
		t.Errorf("regression actions = %+v, want only a controller reopen verified at regression", got)
	}
	if strings.Contains(draft.Body, "F2") {
		t.Errorf("short result = %q, unexpected reference to declined finding", draft.Body)
	}
	published = Publication{Attempt: attempt, Draft: draft, Login: "reviewer"}
	if err := store.recordFindingPublication(ctx, published, attempt, threads); err != nil {
		t.Fatal(err)
	}
	attempt.RoundID = 3
	threads[1].Comments = append(threads[1].Comments, githubReviewComment{
		DatabaseID: 23, Author: "author", ReplyToID: 22, Body: "This is the intended behavior.",
	})
	input, err = store.prepareFindingPass(ctx, attempt, threads, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	writeFindingTestReport(t, report, attempt, `[]`, `[]`)
	draft = findingTestDraft(
		FindingAssessment{KnownID: "F1", Status: findingRegression, Reason: "The first input check was removed."},
	)
	if err := store.recordFindingPass(ctx, attempt, input, report, &draft); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(draft.Body, "discussion_r22") {
		t.Errorf("short result = %q, want no repeated discrepancy for the same evidence", draft.Body)
	}
}

func TestRejectedFixRepliesRequireNewInputOrChangedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, status, assessment, evidence, author, reply string
		resolved                                          bool
		wantReplies                                       int
	}{
		{name: "unchanged evidence at another head", evidence: "same"},
		{name: "new relevant fix evidence", evidence: "new-attempt", wantReplies: 1},
		{name: "same-account human argument", evidence: "same", author: "reviewer", reply: "Fixed it.", wantReplies: 1},
		{name: "other human argument", evidence: "same", author: "author", reply: "Why is this still open?", wantReplies: 1},
		{name: "bot input", evidence: "same", author: "build[bot]", reply: "Build passed."},
		{name: "review command", evidence: "same", author: "author", reply: "/reviewctl review"},
		{name: "controller reply", evidence: "same", author: "reviewer", reply: "Prior explanation.\n<!-- reviewctl:discussion:key:owned -->"},
		{name: "empty input", evidence: "same", author: "author", reply: "  "},
		{name: "manual closure", evidence: "new-attempt", resolved: true, author: "author", reply: "Not in scope."},
		{name: "accepted risk", status: findingAccepted, evidence: "new-attempt", author: "author", reply: "Risk accepted."},
		{name: "withdrawn finding", status: findingWithdrawn, evidence: "new-attempt", author: "author", reply: "This premise is wrong."},
		{name: "unverified assessment", assessment: findingUnverified, evidence: "new-attempt", author: "author", reply: "Fixed it."},
		{name: "regression with new evidence", status: findingRegression, evidence: "new-attempt", wantReplies: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, assessment := tc.status, tc.assessment
			if status == "" {
				status = findingOpen
			}
			if assessment == "" {
				assessment = findingOpen
			}
			thread := githubReviewThread{ID: "owned", IsResolved: tc.resolved,
				Comments: []githubReviewComment{{DatabaseID: 1, Author: "reviewer", Body: "Original finding."}}}
			if tc.author != "" {
				thread.Comments = append(thread.Comments, githubReviewComment{DatabaseID: 2, ReplyToID: 1, Author: tc.author, Body: tc.reply})
			}
			entry := findingRecord{ID: "F1", Status: status, EvidenceKey: tc.evidence, Reason: "The new fix still misses the supported input.",
				Thread: &findingThread{ID: "owned", Resolved: tc.resolved}, VerifiedSHA: "new-head",
				Events: []findingEvent{{Status: assessment}}}
			input := FindingPass{Registry: findingRegistry{Findings: []findingRecord{{ID: "F1", EvidenceKey: "same", VerifiedSHA: "old-head"}}},
				threads: map[string]githubReviewThread{"owned": thread}, login: "reviewer"}
			draft := findingTestDraft()
			draft.prepareFindingPublication(input, findingRegistry{Findings: []findingRecord{entry}}, nil)
			if len(draft.Discussions) != tc.wantReplies {
				t.Fatalf("discussion actions = %+v, want %d replies", draft.Discussions, tc.wantReplies)
			}
			for _, action := range draft.Discussions {
				if action.Action != "reply" || action.ThreadID != "owned" || action.Body != entry.Reason {
					t.Errorf("explanation action = %+v, want a reply in owned with reason %q", action, entry.Reason)
				}
			}
		})
	}
}

func TestOpenReassessmentUpdatesRegressionEvidence(t *testing.T) {
	entry := findingRecord{ID: "F1", Status: findingRegression, EvidenceKey: "old", Reason: "Old evidence."}
	assessment := FindingAssessment{Status: findingOpen, EvidenceKey: "new-fix", Reason: "The new fix still leaves a supported path broken."}
	if err := entry.assess(findingTestAttempt(t, 2, 1, "new-head"), assessment); err != nil {
		t.Fatal(err)
	}
	if entry.Status != findingRegression || entry.EvidenceKey != "new-fix" || entry.Reason != assessment.Reason {
		t.Errorf("regression after reassessment = %+v, want retained regression with the current evidence and explanation", entry)
	}
}

func TestFindingAssessmentCancelsPendingExplanationOnlyWhenSettled(t *testing.T) {
	for _, tc := range []struct {
		status, wantStatus, wantPending string
	}{
		{findingFixed, findingFixed, ""},
		{findingAccepted, findingAccepted, ""},
		{findingWithdrawn, findingWithdrawn, ""},
		{findingUnverified, findingOpen, "pending-explanation"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			entry := findingRecord{ID: "F1", Status: findingOpen, PendingReplyKey: "pending-explanation"}
			assessment := FindingAssessment{Status: tc.status, Reason: "Verified the current disposition."}
			if err := entry.assess(findingTestAttempt(t, 2, 1, "head"), assessment); err != nil {
				t.Fatal(err)
			}
			if entry.Status != tc.wantStatus || entry.PendingReplyKey != tc.wantPending {
				t.Errorf("assessment = %+v, want status=%q and pending explanation=%q", entry, tc.wantStatus, tc.wantPending)
			}
		})
	}
}

func TestLockedSkillFindingIDCompatibility(t *testing.T) {
	path := os.Getenv("REVIEWCTL_LOCKED_SCHEMA")
	if path == "" {
		t.Skip("run make apm-check to validate the frozen review schema")
	}
	if err := validateFindingSchema(path); err != nil {
		t.Fatal(err)
	}
}

func TestFindingSchemaRejectsIncompatibleUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.schema.json")
	before := `{"$defs":{"finding":{"required":["id","title"],"properties":{"id":{"type":"string","description":"Stable across rounds, e.g. F3.","pattern":"^F[1-9][0-9]*$"}}}}}`
	after := strings.Replace(before, "^F[1-9][0-9]*$", "^F[1-9]$", 1)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateFindingSchema(path); err != nil {
		t.Fatalf("original schema: %v", err)
	}
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateFindingSchema(path); err == nil || !strings.Contains(err.Error(), "rejects finding ID F10") {
		t.Errorf("validateFindingSchema(incompatible upgrade) = %v, want rejection of F10", err)
	}
}

func findingTestAttempt(t *testing.T, round int64, pass int, head string) Attempt {
	t.Helper()
	pr, err := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	if err != nil {
		t.Fatal(err)
	}
	return Attempt{PullRequest: pr, RoundID: round, Pass: pass, HeadSHA: head}
}

func findingTestDraft(assessments ...FindingAssessment) ReviewDraft {
	return ReviewDraft{Verdict: "APPROVE", Body: "Review complete.", FindingAssessments: assessments}
}

func writeFindingTestReport(t *testing.T, path string, attempt Attempt, findings, previous string) {
	t.Helper()
	report := map[string]any{
		"schema_version": 1, "target": map[string]string{"platform": "github", "url": attempt.URL},
		"revision": map[string]string{"head": attempt.HeadSHA}, "result": "approve",
		"findings": json.RawMessage(findings), "previous_findings": json.RawMessage(previous),
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
