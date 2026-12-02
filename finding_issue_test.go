package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func findingIssueFixture(t *testing.T) (Config, PullRequest, *Store, string, []githubReviewThread, time.Time) {
	t.Helper()
	cfg, pr, store, temp := publicationFixture(t)
	cfg.TrustedAuthors = append(cfg.TrustedAuthors, "owner")
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "transfer")
	baseline := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	threads := []githubReviewThread{
		{ID: "owned", Comments: []githubReviewComment{
			{DatabaseID: 1, Author: "reviewer", ReviewBody: reviewMarkerPrefix(pr) + "fixture -->", Body: "Worker loses queued jobs\n\nRestarting drops pending jobs. Persist them before acknowledging the request."},
			{DatabaseID: 2, ReplyToID: 1, Author: "owner", Body: "Please move this finding to a separate issue and close this thread.", CreatedAt: baseline.Add(time.Second)},
		}},
		{ID: "other", Comments: []githubReviewComment{
			{DatabaseID: 10, Author: "reviewer", ReviewBody: reviewMarkerPrefix(pr) + "fixture -->", Body: "Independent defect"},
		}},
	}
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	if err := store.saveReviewInputCursor(context.Background(), cfg.Repositories[0], reviewInputCursor{Baseline: baseline, Latest: baseline}); err != nil {
		t.Fatal(err)
	}
	return cfg, pr, store, temp, threads, baseline
}

func TestHumanRequestTransfersOnlyItsFindingDuringDiscovery(t *testing.T) {
	cfg, pr, store, temp, threads, _ := findingIssueFixture(t)
	request := threads[0].Comments[1]
	writeRoundFixture(t, filepath.Join(temp, "published.review-inputs.json"), [][]map[string]any{{{
		"id": request.DatabaseID, "body": request.Body, "created_at": request.CreatedAt, "in_reply_to_id": 1,
		"user": map[string]string{"login": request.Author}, "pull_request_url": "https://api.github.com/repos/acme/service/pulls/7",
	}}})
	ctx := context.Background()
	snapshot := discoverySnapshot(pr.Repository, pr.Number, "head", false)
	snapshot.Author = "owner"
	for range 2 {
		if added, err := store.pollRepositoryReviewInputs(ctx, cfg, cfg.Repositories[0], []pullRequestSnapshot{snapshot}); err != nil || added != 0 {
			t.Fatalf("transfer request discovery enqueued %d, error=%v; want no code review", added, err)
		}
	}
	current, err := listGitHubReviewThreads(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if !current[0].IsResolved || current[1].IsResolved || len(current[0].Comments) != 3 {
		t.Fatalf("threads after transfer = %+v; want only requested thread resolved with one link reply", current)
	}
	input, err := store.prepareFindingPass(ctx, Attempt{PullRequest: pr, RoundID: 1, Pass: 1}, current, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	entry := input.Registry.byThread("owned")
	if entry == nil || entry.IssueTransfer == nil || !entry.IssueTransfer.Completed ||
		entry.IssueTransfer.URL != "https://github.com/acme/service/issues/42" || entry.Status != findingOpen || !entry.declined() {
		t.Fatalf("transferred finding = %+v; want excluded finding with issue URL and no verified fix", entry)
	}
	if input.Registry.byThread("other").declined() {
		t.Error("independent finding was excluded")
	}
	var issue findingIssue
	data, err := os.ReadFile(filepath.Join(temp, "published.issue.json"))
	if err != nil || json.Unmarshal(data, &issue) != nil {
		t.Fatalf("read created issue: %v, body=%s", err, data)
	}
	for _, text := range []string{"F2", pr.URL, "#discussion_r1", "#discussion_r2", "Restarting drops pending jobs", "@owner"} {
		if !strings.Contains(issue.Body, text) {
			t.Errorf("issue body = %q; missing %q", issue.Body, text)
		}
	}
	if issue.Type == nil || issue.Type.Name != "Bug" {
		t.Errorf("issue type = %+v; want Bug", issue.Type)
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 1 {
		t.Errorf("issue creations = %d, want 1", count)
	}
	current[0].IsResolved = false
	input, err = store.prepareFindingPass(ctx, Attempt{PullRequest: pr}, current, "reviewer")
	if err != nil || !input.Registry.byThread("owned").declined() || len(input.DeclinedDiscussions[entry.Thread.URL]) != 3 {
		t.Errorf("reopened transferred finding = %+v, error=%v; want exclusion retained with discussion evidence", input, err)
	}
	draft := ReviewDraft{}
	draft.prepareFindingPublication(input, input.Registry, nil)
	if len(draft.Discussions) != 0 {
		t.Errorf("publication actions = %+v; want no action for transferred finding", draft.Discussions)
	}
}

func TestIssueTransferIgnoresUnrequestedFindings(t *testing.T) {
	for _, name := range []string{"untrusted account", "bot account", "old request", "foreign thread", "root comment", "ordinary reply", "slash command", "already resolved", "publication disabled"} {
		t.Run(name, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			switch name {
			case "untrusted account":
				threads[0].Comments[1].Author = "stranger"
			case "bot account":
				threads[0].Comments[1].Author = "dependabot[bot]"
			case "old request":
				threads[0].Comments[1].CreatedAt = baseline
			case "foreign thread":
				threads[0].Comments[0].Author = "another-reviewer"
			case "root comment":
				threads[0].Comments[1].ReplyToID = 0
			case "ordinary reply":
				threads[0].Comments[1].Body = "The proposed fix is in the latest commit."
				t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "none")
			case "slash command":
				threads[0].Comments[1].Body = "/reviewctl issue\nAlso fix this first."
			case "already resolved":
				threads[0].IsResolved = true
			case "publication disabled":
				cfg.Publish = false
			}
			writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err != nil {
				t.Fatal(err)
			}
			if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
				t.Errorf("issue creations = %d, want 0", count)
			}
		})
	}
}

func TestIssueTransferRecoversAfterRestartWithoutDuplicates(t *testing.T) {
	for _, failure := range []string{"REVIEWCTL_FAKE_LOST_ISSUE_RESPONSE", "REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "REVIEWCTL_FAKE_ISSUE_READBACK_FAILURE", "REVIEWCTL_FAKE_RESOLVE_FAILURE"} {
		t.Run(failure, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			ctx := context.Background()
			t.Setenv(failure, "1")
			if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil {
				t.Fatal("transfer succeeded during injected delivery failure")
			}
			current, err := listGitHubReviewThreads(ctx, pr)
			if err != nil || current[0].IsResolved {
				t.Fatalf("thread after interrupted delivery = %+v, %v; want open", current, err)
			}
			path := store.path
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			t.Setenv(failure, "")
			for range 2 {
				if err := reopened.processFindingReplies(ctx, cfg, pr, "reviewer", current, baseline); err != nil {
					t.Fatal(err)
				}
			}
			current, err = listGitHubReviewThreads(ctx, pr)
			if err != nil || !current[0].IsResolved || len(current[0].Comments) != 3 {
				t.Errorf("recovered thread = %+v, error=%v; want resolved with one reply", current, err)
			}
			if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 1 {
				t.Errorf("issue creations after restart = %d, want 1", count)
			}
		})
	}
}

func TestIssueTransferRecoversResolutionWithLostResponse(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_LOST_RESOLVE_RESPONSE", "1")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil {
		t.Fatal("lost resolution response returned no error")
	}
	t.Setenv("REVIEWCTL_FAKE_LOST_RESOLVE_RESPONSE", "")
	current, err := listGitHubReviewThreads(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", current, baseline); err != nil {
		t.Fatal(err)
	}
	input, err := store.prepareFindingPass(ctx, Attempt{PullRequest: pr}, current, "reviewer")
	if err != nil || !input.Registry.byThread("owned").IssueTransfer.Completed || len(current[0].Comments) != 3 {
		t.Errorf("recovered resolved transfer = %+v, error=%v; want completed with one link reply", input, err)
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 1 {
		t.Errorf("issue creations after lost resolve response = %d, want 1", count)
	}
}

func TestIssueTransferRecoversLinkAfterAnotherTrustedUserRepeatsRequest(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	cfg.TrustedAuthors = append(cfg.TrustedAuthors, "second-owner")
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "1")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil {
		t.Fatal("lost link response returned no error")
	}
	current, err := listGitHubReviewThreads(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	current[0].Comments = append(current[0].Comments, githubReviewComment{
		DatabaseID: 12, ReplyToID: 1, Author: "second-owner", Body: "Please create a separate ticket for this finding.", CreatedAt: baseline.Add(2 * time.Second),
	})
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), current)
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", current, baseline); err != nil {
		t.Fatal(err)
	}
	if len(current[0].Comments) != 4 || !current[0].IsResolved {
		t.Errorf("recovered repeated request = %+v; want two human requests, one finding, one link, and resolved thread", current[0])
	}
	if count := readTestCounter(filepath.Join(temp, "published.reply-attempts")); count != 1 {
		t.Errorf("link reply attempts after second requester = %d, want 1", count)
	}
}

func TestIssueTransferRechecksRequestBeforeWriting(t *testing.T) {
	for _, name := range []string{"request edited", "request removed", "finding edited"} {
		t.Run(name, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			var changed []githubReviewThread
			data, _ := json.Marshal(threads)
			if err := json.Unmarshal(data, &changed); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "request edited":
				changed[0].Comments[1].Body = "Keep this in the PR."
			case "request removed":
				changed[0].Comments = changed[0].Comments[:1]
			case "finding edited":
				changed[0].Comments[0].Body = "A different finding"
			}
			writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), changed)
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err == nil {
				t.Fatal("changed transfer input returned no error")
			}
			if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
				t.Errorf("issue creations after changed input = %d, want 0", count)
			}
		})
	}
}

func TestIssueTransferRejectsUncertainCreationUntilAnotherRequest(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_ISSUE_CREATE_FAILURE", "1")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil {
		t.Fatal("creation failure returned no error")
	}
	t.Setenv("REVIEWCTL_FAKE_ISSUE_CREATE_FAILURE", "")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil || !strings.Contains(err.Error(), "issue creation is uncertain") {
		t.Fatalf("uncertain retry error = %v; want manual verification remedy", err)
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-attempts")); count != 1 {
		t.Fatalf("creation attempts before new request = %d, want 1", count)
	}
	request := threads[0].Comments[1]
	request.DatabaseID = 3
	threads[0].Comments = append(threads[0].Comments, request)
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-attempts")); count != 2 {
		t.Errorf("creation attempts after new request = %d, want 2", count)
	}
}

func TestIssueTransferClassificationFailuresKeepThreadOpen(t *testing.T) {
	for _, name := range []string{"types inaccessible", "missing classification", "type dropped", "label dropped"} {
		t.Run(name, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			switch name {
			case "types inaccessible":
				t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPE_FAILURE", "1")
			case "missing classification":
				t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPES", "[]")
				t.Setenv("REVIEWCTL_FAKE_ISSUE_LABELS", "[[]]")
			case "type dropped":
				t.Setenv("REVIEWCTL_FAKE_ISSUE_DROP_TYPE", "1")
			case "label dropped":
				t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPES", "[]")
				t.Setenv("REVIEWCTL_FAKE_ISSUE_DROP_LABEL", "1")
			}
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err == nil {
				t.Fatal("classification failure returned no error")
			}
			if current, err := listGitHubReviewThreads(context.Background(), pr); err != nil || current[0].IsResolved {
				t.Errorf("thread after classification failure = %+v, error=%v; want open", current, err)
			}
			if count := readTestCounter(filepath.Join(temp, "published.reply-attempts")); count != 0 {
				t.Errorf("link replies before classification verified = %d, want 0", count)
			}
		})
	}
}

func TestIssueTransferUsesExistingBugLabelWithoutIssueTypes(t *testing.T) {
	cfg, pr, store, _, threads, baseline := findingIssueFixture(t)
	t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPES", "[]")
	if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
	}
	if !threads[0].IsResolved {
		t.Errorf("thread resolved = %t, want true", threads[0].IsResolved)
	}
	if body := threads[0].Comments[2].Body; !strings.Contains(body, "Used the `bug` label") {
		t.Errorf("transfer reply = %q; want classification fallback disclosed", body)
	}
}

func TestFindingIssueClassificationSelectsEnabledType(t *testing.T) {
	for _, test := range []struct{ name, types, want string }{
		{"Bug preferred to Task", `[{"name":"Task","is_enabled":true},{"name":"Bug","is_enabled":true}]`, "Bug"},
		{"Task with disabled Bug", `[{"name":"Bug","is_enabled":false},{"name":"Task","is_enabled":true}]`, "Task"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, pr, _, _, _, _ := findingIssueFixture(t)
			t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPES", test.types)
			kind, label, err := findingIssueClassification(context.Background(), pr)
			if err != nil || kind != test.want || label != "" {
				t.Errorf("classification = %q, %q, %v; want %q, empty label, nil", kind, label, err, test.want)
			}
		})
	}
}

func TestFindingIssueClassificationConfirmsRepositoryBeforeUnavailableTypeFallback(t *testing.T) {
	_, pr, _, _, _, _ := findingIssueFixture(t)
	t.Setenv("REVIEWCTL_FAKE_ISSUE_TYPE_NOT_FOUND", "1")
	kind, label, err := findingIssueClassification(context.Background(), pr)
	if err != nil || kind != "" || label != "bug" {
		t.Errorf("classification without type endpoint = %q, %q, %v; want empty type, bug, nil", kind, label, err)
	}
}

func TestIssueTransferWorksWhileReviewIsPaused(t *testing.T) {
	cfg, pr, store, _, threads, baseline := findingIssueFixture(t)
	ctx := context.Background()
	if _, err := store.applyReviewInputs(ctx, pr, []reviewInput{{Source: "conversation", ID: 100, Created: baseline, Action: "pause"}}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pollReviewInput(ctx, cfg, pr, "dependabot[bot]", "reviewer", threads); err != nil {
		t.Fatal(err)
	}
	allowed, err := store.reviewAllowed(ctx, pr)
	if err != nil || allowed || !threads[0].IsResolved {
		t.Errorf("paused transfer: allowed=%t, resolved=%t, error=%v; want false, true, nil", allowed, threads[0].IsResolved, err)
	}
}

func TestTransferRequestInPRConversationDoesNotScheduleReview(t *testing.T) {
	cfg := Config{TrustedAuthors: []string{"owner"}}
	baseline := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	comment := reviewInputComment{ID: 2, CreatedAt: baseline.Add(time.Second), Body: "Please create a separate ticket for this finding."}
	comment.User.Login = "owner"
	if inputs := newConversationInputs(cfg, []reviewInputComment{comment}, baseline); len(inputs) != 0 {
		t.Errorf("PR conversation inputs = %+v, want none", inputs)
	}
}

func TestFindingIssueValidationRejectsForeignOrIncompleteIssues(t *testing.T) {
	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	const marker = "<!-- reviewctl:issue-transfer:acme/service#7:1 -->"
	for _, name := range []string{"matching issue", "foreign repository", "foreign author", "pull request", "missing number", "missing marker"} {
		t.Run(name, func(t *testing.T) {
			issue := findingIssue{Number: 42, URL: "https://github.com/acme/service/issues/42", Body: "Finding evidence\n\n" + marker}
			issue.User.Login = "reviewer"
			switch name {
			case "foreign repository":
				issue.URL = "https://github.com/acme/other/issues/42"
			case "foreign author":
				issue.User.Login = "stranger"
			case "pull request":
				issue.PullRequest = map[string]string{"url": "https://github.com/acme/service/pull/42"}
			case "missing number":
				issue.Number = 0
			case "missing marker":
				issue.Body = "Finding evidence"
			}
			err := validateFindingIssue(issue, pr, "reviewer", marker)
			if (err == nil) != (name == "matching issue") {
				t.Errorf("validateFindingIssue(%+v) = %v; want valid=%t", issue, err, name == "matching issue")
			}
		})
	}
}

func helperFindingIssueGH(args []string) bool {
	if len(args) < 2 || args[0] != "api" {
		return false
	}
	state := os.Getenv("REVIEWCTL_FAKE_STATE")
	switch {
	case args[1] == "repos/acme/service/issue-types":
		if os.Getenv("REVIEWCTL_FAKE_ISSUE_TYPE_NOT_FOUND") != "" {
			fmt.Fprintln(os.Stderr, "gh: not found (HTTP 404)")
			os.Exit(1)
		}
		if os.Getenv("REVIEWCTL_FAKE_ISSUE_TYPE_FAILURE") != "" {
			fmt.Fprintln(os.Stderr, "gh: forbidden (HTTP 403)")
			os.Exit(1)
		}
		data := os.Getenv("REVIEWCTL_FAKE_ISSUE_TYPES")
		if data == "" {
			data = `[{"name":"Bug","is_enabled":true}]`
		}
		fmt.Print(data)
	case args[1] == "repos/acme/service" && os.Getenv("REVIEWCTL_FAKE_ISSUE_TYPE_NOT_FOUND") != "":
		fmt.Print(`{"name":"service"}`)
	case args[1] == "repos/acme/service/labels?per_page=100":
		data := os.Getenv("REVIEWCTL_FAKE_ISSUE_LABELS")
		if data == "" {
			data = `[[{"name":"bug"}]]`
		}
		fmt.Print(data)
	case strings.HasPrefix(args[1], "repos/acme/service/issues?state=all&"):
		data, err := os.ReadFile(state + ".issue.json")
		if os.IsNotExist(err) {
			fmt.Print("[[]]")
		} else if err != nil {
			os.Exit(76)
		} else {
			fmt.Printf("[[%s]]", data)
		}
	case args[1] == "repos/acme/service/issues/42":
		if os.Getenv("REVIEWCTL_FAKE_ISSUE_READBACK_FAILURE") != "" {
			os.Exit(76)
		}
		data, err := os.ReadFile(state + ".issue.json")
		if err != nil {
			os.Exit(76)
		}
		os.Stdout.Write(data)
	case len(args) >= 4 && args[1] == "--method" && args[2] == "POST" && args[3] == "repos/acme/service/issues":
		writeHelperCounter(state + ".issue-attempts")
		if os.Getenv("REVIEWCTL_FAKE_ISSUE_CREATE_FAILURE") != "" {
			os.Exit(76)
		}
		var payload map[string]any
		if json.NewDecoder(os.Stdin).Decode(&payload) != nil {
			os.Exit(76)
		}
		issue := map[string]any{"number": 42, "html_url": "https://github.com/acme/service/issues/42", "title": payload["title"],
			"body": payload["body"], "user": map[string]string{"login": "reviewer"}, "labels": []any{}}
		if name, ok := payload["type"].(string); ok && os.Getenv("REVIEWCTL_FAKE_ISSUE_DROP_TYPE") == "" {
			issue["type"] = map[string]string{"name": name}
		}
		if labels, ok := payload["labels"].([]any); ok && os.Getenv("REVIEWCTL_FAKE_ISSUE_DROP_LABEL") == "" {
			for _, label := range labels {
				issue["labels"] = append(issue["labels"].([]any), map[string]any{"name": label})
			}
		}
		data, _ := json.Marshal(issue)
		if os.WriteFile(state+".issue.json", data, 0o600) != nil {
			os.Exit(76)
		}
		writeHelperCounter(state + ".issue-posts")
		if os.Getenv("REVIEWCTL_FAKE_LOST_ISSUE_RESPONSE") != "" {
			os.Exit(76)
		}
		os.Stdout.Write(data)
	default:
		return false
	}
	return true
}

func writeHelperCounter(path string) {
	if os.WriteFile(path, []byte(fmt.Sprint(readTestCounter(path)+1)), 0o600) != nil {
		os.Exit(76)
	}
}
