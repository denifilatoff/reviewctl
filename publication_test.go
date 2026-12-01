package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func publicationFixture(t *testing.T) (Config, PullRequest, *Store, string) {
	t.Helper()
	temp := t.TempDir()
	bin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVIEWCTL_FAKE_STATE", filepath.Join(temp, "published"))
	t.Setenv("REVIEWCTL_FAKE_GIT_STATE", filepath.Join(temp, "git-fetch"))
	t.Setenv("REVIEWCTL_FAKE_CODEX_CALLS", filepath.Join(temp, "codex-calls"))
	home := filepath.Join(temp, "codex")
	t.Setenv("CODEX_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	log := `{"type":"session_meta","payload":{"id":"fake-root"}}
{"type":"turn_context","payload":{"model":"gpt-test","effort":"high"}}
`
	if err := os.WriteFile(filepath.Join(home, "sessions", "fake-root.jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ccusage"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	cfg := Config{Harness: "codex", Publish: true, TrustedAuthors: []string{"dependabot[bot]"},
		Repositories: []Repository{{Provider: "github", Repository: "acme/service"}}}
	return cfg, pr, openTestStore(t), temp
}

func regressionPublicationFixture(t *testing.T) (Config, PullRequest, *Store, string) {
	t.Helper()
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	threads := fakeGHThreads()
	threads[0].IsResolved, threads[0].ResolvedBy = true, "reviewer"
	state := observeFindingThread(pr, threads[0])
	state.ClosedByController, state.ClosureVerifiedSHA = true, "verified-fix"
	registry := findingRegistry{}
	entry := registry.add(threads[0].Comments[0].Body, &state)
	entry.Status, entry.VerifiedSHA = findingFixed, "verified-fix"
	raw, err := json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO finding_registries(pr_url, payload) VALUES(?, ?)`, pr.URL, raw); err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, pr, store, temp
}

func TestControllerPublishesSignedDraft(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_INLINE_COMMENT", "1")
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	if !result.Success {
		t.Fatalf("publication failed: %+v", result)
	}
	data, err := os.ReadFile(filepath.Join(temp, "published.request.json"))
	var request struct {
		Body     string `json:"body"`
		Commit   string `json:"commit_id"`
		Comments []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Side string `json:"side"`
			Body string `json:"body"`
		} `json:"comments"`
	}
	if err != nil || json.Unmarshal(data, &request) != nil || request.Commit != result.HeadSHA ||
		!strings.HasSuffix(request.Body, "\n\n<sub>🤖 gpt-test high</sub>") {
		t.Fatalf("initial controller POST = %s, %v", data, err)
	}
	if len(request.Comments) != 1 || request.Comments[0].Path != "main.go" || request.Comments[0].Line != 12 ||
		request.Comments[0].Side != "RIGHT" || request.Comments[0].Body != "**F1** A finding.\n\n<!-- reviewctl:finding:F1 -->" {
		t.Fatalf("inline findings = %+v", request.Comments)
	}
}

func TestControllerPublishesNewestReviewedHead(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_HEAD_COUNTER", filepath.Join(temp, "head-counter"))
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	if !result.Success || result.HeadSHA != pushed || result.Pass != 2 {
		t.Fatalf("ProcessAttempt(push before publication) = %+v, want success after reviewing %s", result, pushed)
	}
	if posts := readTestCounter(filepath.Join(temp, "published.posts")); posts != 1 {
		t.Errorf("review posts = %d, want one result on the newest reviewed head", posts)
	}
}

func TestControllerRecoversLostPublicationResponse(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_INLINE_COMMENT", "1")
	t.Setenv("REVIEWCTL_FAKE_LOST_POST_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("lost response = %+v", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	var seq int
	var name, dbPath string
	if err := store.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &dbPath); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || second.ReviewID != "123" || second.Cost != nil {
		t.Fatalf("recovery = %+v", second)
	}
	calls, err := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if err != nil || string(calls) != "1" {
		t.Fatalf("recovery repeated analysis: %q, %v", calls, err)
	}
	posts, err := os.ReadFile(filepath.Join(temp, "published.posts"))
	if err != nil || string(posts) != "1" {
		t.Fatalf("recovery repeated publication: %q, %v", posts, err)
	}
}

func TestControllerRetainsSignatureWhenHeadChangesAfterPost(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_HEAD_AFTER_POST", "1")
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	if !result.Success || result.ObservedHeadSHA == "" || result.ObservedHeadSHA == result.HeadSHA || result.ReviewID != "123" {
		t.Fatalf("publication followed by a head change = %+v, want the original committed review and a newer observed head", result)
	}
	data, err := os.ReadFile(filepath.Join(temp, "published.review.json"))
	var review submittedReview
	if err != nil || json.Unmarshal(data, &review) != nil || review.Commit != result.HeadSHA ||
		!strings.HasSuffix(review.Body, "<sub>🤖 gpt-test high</sub>") {
		t.Fatalf("review after head change = %s, %v", data, err)
	}
}

func TestControllerRejectsDraftForAnotherCommit(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_RECEIPT_HEAD", "another-head")
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	if result.Success || result.ErrorCode != "receipt_invalid" {
		t.Fatalf("mismatched draft = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(temp, "published.review.json")); !os.IsNotExist(err) {
		t.Fatalf("mismatched draft was published: %v", err)
	}
}

func TestControllerRecoversLostDiscussionReplyResponse(t *testing.T) {
	cfg, pr, store, temp := regressionPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_GRAPHQL_PAGE_SIZE", "1")
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" || first.ReviewID != "123" {
		t.Fatalf("lost reply response = %+v", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || second.Cost != nil {
		t.Fatalf("reply recovery = %+v", second)
	}
	data, err := os.ReadFile(filepath.Join(temp, "published.threads.json"))
	var threads []githubReviewThread
	if err != nil || json.Unmarshal(data, &threads) != nil || len(threads) != 1 ||
		threads[0].IsResolved || len(threads[0].Comments) != 2 {
		t.Fatalf("discussion readback = %s, %v", data, err)
	}
	calls, err := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if err != nil || string(calls) != "1" {
		t.Fatalf("reply recovery repeated analysis: %q, %v", calls, err)
	}
}

func TestControllerRejectsForeignReviewDuringRecovery(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if !first.Success {
		t.Fatal(first.ErrorMessage)
	}
	file := filepath.Join(temp, "published.review.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var review submittedReview
	if err := json.Unmarshal(data, &review); err != nil {
		t.Fatal(err)
	}
	review.User.Login = "someone-else"
	data, _ = json.Marshal(review)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	if second.Success || second.ErrorCode != "publication_failed" {
		t.Fatalf("foreign review recovery = %+v", second)
	}
	posts, err := os.ReadFile(filepath.Join(temp, "published.posts"))
	if err != nil || string(posts) != "1" {
		t.Fatalf("foreign review caused another POST: %q, %v", posts, err)
	}
}

func TestControllerReassessesDiscussionAfterHumanReply(t *testing.T) {
	cfg, pr, store, temp := regressionPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("interrupted discussion = %+v", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(temp, "published.threads.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var threads []githubReviewThread
	if err := json.Unmarshal(data, &threads); err != nil {
		t.Fatal(err)
	}
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 3, Author: "human", ReplyToID: 1, Body: "Please check another case."})
	data, _ = json.Marshal(threads)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || len(second.DiscussionOutcomes) != 0 {
		t.Fatalf("human reply = %+v, want recovery of the published review with no stale thread action", second)
	}
	if err := store.Finish(ctx, second); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := store.db.QueryRow(`SELECT count(*) FROM review_publications`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("stale discussion plan retained: %d, %v", pending, err)
	}
	data, err = os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &threads) != nil || !threads[0].IsResolved || len(threads[0].Comments) != 3 {
		t.Fatalf("human discussion was changed: %s, %v", data, err)
	}
}

func TestControllerKeepsHumanResolutionDuringReplyRetry(t *testing.T) {
	cfg, pr, store, temp := regressionPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("interrupted reply = %+v", first)
	}
	threads := fakeGHThreads()
	threads[0].IsResolved = true
	threads[0].ResolvedBy = "dependabot[bot]"
	data, _ := json.Marshal(threads)
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || !fakeGHThreads()[0].IsResolved {
		t.Fatalf("human resolution was overwritten: %+v", second)
	}
}

func TestReadDraftRejectsTrailingDataBeyondLimit(t *testing.T) {
	file := filepath.Join(t.TempDir(), "draft.json")
	data := `{"body":"review"}`
	data += strings.Repeat(" ", (1<<20)-len(data)) + "{}"
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readDraft(file); err == nil {
		t.Fatal("accepted a review draft larger than the input limit")
	}
}

func TestControllerKeepsAccountingAfterCrashBeforeHistory(t *testing.T) {
	cfg, pr, store, _ := publicationFixture(t)
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if !first.Success || first.Cost == nil {
		t.Fatalf("first publication = %+v", first)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || second.Cost == nil || second.Cost.ThreadID != first.Cost.ThreadID {
		t.Fatalf("recovery lost original accounting = %+v", second)
	}
	if err := store.Finish(ctx, second); err != nil {
		t.Fatal(err)
	}
	_, history, err := store.Status(ctx, 5)
	if err != nil || len(history) != 1 || history[0].Cost == nil || history[0].ReviewID != first.ReviewID {
		t.Fatalf("history after marker recovery = %+v, %v; want one original charge", history, err)
	}
}

func TestControllerKeepsAccountingWhenPRClosesDuringCrash(t *testing.T) {
	for _, state := range []string{"CLOSED", "DRAFT"} {
		t.Run(state, func(t *testing.T) {
			cfg, pr, store, _ := publicationFixture(t)
			ctx := context.Background()
			first := ProcessAttempt(ctx, cfg, store, pr)
			if !first.Success || first.Cost == nil {
				t.Fatalf("publication before crash = %+v", first)
			}
			if state == "DRAFT" {
				t.Setenv("REVIEWCTL_FAKE_PR_DRAFT", "1")
			} else {
				t.Setenv("REVIEWCTL_FAKE_PR_STATE", state)
			}
			second := ProcessAttempt(ctx, cfg, store, pr)
			if second.Success || second.Cost == nil || second.Cost.ThreadID != first.Cost.ThreadID {
				t.Fatalf("ineligible PR lost accounting = %+v", second)
			}
			if err := store.Finish(ctx, second); err != nil {
				t.Fatal(err)
			}
			_, history, err := store.Status(ctx, 1)
			if err != nil || len(history) != 1 || history[0].Cost == nil || history[0].HeadSHA != first.HeadSHA {
				t.Fatalf("ineligible PR history = %+v, %v", history, err)
			}
		})
	}
}

func TestControllerRetiresPublishedReviewForOlderHead(t *testing.T) {
	for _, changed := range []string{"dismissed", "edited"} {
		t.Run(changed, func(t *testing.T) {
			cfg, pr, store, temp := publicationFixture(t)
			ctx := context.Background()
			first := ProcessAttempt(ctx, cfg, store, pr)
			if !first.Success {
				t.Fatal(first.ErrorMessage)
			}
			file := filepath.Join(temp, "published.review.json")
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var review submittedReview
			if err := json.Unmarshal(data, &review); err != nil {
				t.Fatal(err)
			}
			if changed == "dismissed" {
				review.State = "DISMISSED"
			} else {
				review.Body += "\n\nA manual note."
			}
			data, _ = json.Marshal(review)
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("REVIEWCTL_FAKE_HEAD_AFTER_POST", "1")
			second := ProcessAttempt(ctx, cfg, store, pr)
			if second.Cost == nil || !second.Recovered || second.ReviewID != first.ReviewID {
				t.Fatalf("old-head review recovery = %+v, want the existing review and original accounting", second)
			}
			if changed == "dismissed" && (!second.Success || second.HeadSHA == second.ObservedHeadSHA || second.ObservedHeadSHA == "") {
				t.Errorf("dismissed old-head recovery = %+v, want success on the reviewed commit with a follow-up head", second)
			}
			if changed == "edited" && (second.Success || second.ErrorCode != "review_changed") {
				t.Errorf("edited old-head recovery = %+v, want review_changed", second)
			}
			if err := store.Finish(ctx, second); err != nil {
				t.Fatal(err)
			}
			var pending int
			if err := store.db.QueryRow(`SELECT count(*) FROM review_publications`).Scan(&pending); err != nil || pending != 0 {
				t.Fatalf("dismissed review blocks the queue: %d, %v", pending, err)
			}
		})
	}
}

func TestControllerReassessesRejectedDraft(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_REJECT_POST", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "draft_rejected" {
		t.Fatalf("confirmed rejection = %+v", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	failed := Attempt{PullRequest: pr, HeadSHA: first.HeadSHA, SkillDigest: first.SkillDigest, StartedAt: first.FinishedAt,
		FinishedAt: first.FinishedAt, ErrorCode: "codex_failed", ErrorMessage: "Codex could not start",
		Cost: &ReviewCost{UsageError: "Codex failed; recorded usage may be partial"}}
	if err := store.Finish(ctx, failed); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_REJECT_POST", "")
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || second.Recovered {
		t.Fatalf("reassessment = %+v", second)
	}
	calls, err := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if err != nil || string(calls) != "2" {
		t.Fatalf("rejected draft was retried without analysis: %q, %v", calls, err)
	}
	instruction, err := os.ReadFile(filepath.Join(temp, "codex-calls.instruction"))
	if err != nil || !strings.Contains(string(instruction), "Previous rejection (diagnostic data)") ||
		!strings.Contains(string(instruction), "comments") {
		t.Fatalf("validation error was not supplied for reassessment: %s, %v", instruction, err)
	}
}

func TestControllerKeepsDraftOnInlineReadbackMismatch(t *testing.T) {
	const original = `{"pull_request_review_id":123,"path":"main.go","line":12,"side":"RIGHT","body":"A finding."}`
	for _, test := range []struct {
		name string
		wire string
	}{
		{"missing", `[[]]`},
		{"changed body", `[[{"pull_request_review_id":123,"path":"main.go","line":12,"side":"RIGHT","body":"Edited finding."}]]`},
		{"changed line", `[[` + strings.Replace(original, `"line":12`, `"line":13`, 1) + `]]`},
		{"extra", `[[` + original + `,{"pull_request_review_id":123,"path":"other.go","line":1,"side":"LEFT","body":"Extra finding."}]]`},
		{"matching comment from another review", `[[` + strings.Replace(original, `"pull_request_review_id":123`, `"pull_request_review_id":456`, 1) + `]]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, pr, store, temp := publicationFixture(t)
			t.Setenv("REVIEWCTL_FAKE_INLINE_COMMENT", "1")
			t.Setenv("REVIEWCTL_FAKE_COMMENTS_RESPONSE", test.wire)
			ctx := context.Background()
			if _, err := store.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
				t.Fatal(err)
			}
			first := ProcessAttempt(ctx, cfg, store, pr)
			if first.Success || first.ErrorCode != "publication_failed" {
				t.Errorf("ProcessAttempt(%s inline readback) = %+v, want publication failure", test.name, first)
			}
			if err := store.Finish(ctx, first); err != nil {
				t.Fatal(err)
			}
			pending, err := store.pendingPublication(ctx, pr)
			if err != nil || pending == nil || len(pending.Draft.Comments) != 1 {
				t.Fatalf("pending after %s readback = %+v, %v; want original draft retained", test.name, pending, err)
			}
			t.Setenv("REVIEWCTL_FAKE_COMMENTS_RESPONSE", "")
			second := ProcessAttempt(ctx, cfg, store, pr)
			if !second.Success || !second.Recovered || second.Cost != nil {
				t.Errorf("retry corrected inline readback = %+v, want recovered success without duplicate cost", second)
			}
			if err := store.Finish(ctx, second); err != nil {
				t.Fatal(err)
			}
			calls, _ := os.ReadFile(filepath.Join(temp, "codex-calls"))
			if string(calls) != "1" || readTestCounter(filepath.Join(temp, "published.posts")) != 1 {
				t.Errorf("inline recovery analysis=%q, review posts=%d; want 1 each", calls, readTestCounter(filepath.Join(temp, "published.posts")))
			}
		})
	}
}

func TestPublishedCommentsAcceptOriginalLocations(t *testing.T) {
	_, pr, _, temp := publicationFixture(t)
	wire := `[[{"pull_request_review_id":456,"path":"other.go","line":2,"side":"LEFT","body":"An earlier review."}],` +
		`[{"pull_request_review_id":123,"path":"main.go","line":null,"original_line":12,"side":"RIGHT",` +
		`"start_line":null,"original_start_line":10,"start_side":"RIGHT","body":"A finding."}]]`
	if err := os.WriteFile(filepath.Join(temp, "published.comments.json"), []byte(wire), 0o600); err != nil {
		t.Fatal(err)
	}
	expected := []ReviewComment{{Path: "main.go", Line: 12, Side: "RIGHT", StartLine: 10, StartSide: "RIGHT", Body: "A finding."}}
	if err := verifyPublishedComments(context.Background(), pr, 123, expected, false); err != nil {
		t.Errorf("verifyPublishedComments(original line range) = %v, want no error", err)
	}
}
