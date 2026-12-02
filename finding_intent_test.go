package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAmbiguousTransferAsksOnceAndWaitsForConfirmation(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	threads[0].Comments[1].Body = "Maybe this should be a separate ticket?"
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "clarify")
	ctx := context.Background()
	for range 2 {
		if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
			t.Fatal(err)
		}
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
		t.Errorf("issue creations before confirmation = %d, want 0", count)
	}
	if threads[0].IsResolved || len(threads[0].Comments) != 3 || !strings.Contains(threads[0].Comments[2].Body, "Do you want me to create a separate issue") {
		t.Fatalf("clarification thread = %+v; want one question and an open thread", threads[0])
	}
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 12, ReplyToID: 1, Author: "owner", Body: "Yes, please do that.", CreatedAt: baseline.Add(2 * time.Second),
	})
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "transfer")
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
	}
	if !threads[0].IsResolved || readTestCounter(filepath.Join(temp, "published.issue-posts")) != 1 {
		t.Errorf("confirmed transfer = %+v; want resolved with one issue", threads[0])
	}
}

func TestFindingIntentNoneKeepsOrdinaryAuthorFeedback(t *testing.T) {
	cfg, pr, store, temp, threads, _ := findingIssueFixture(t)
	threads[0].Comments[1].Author = "owner"
	threads[0].Comments[1].Body = "The fix now persists pending jobs. Please check the latest commit."
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "none")
	if added, err := store.pollReviewInput(context.Background(), cfg, pr, "owner", "reviewer", threads); err != nil || added != 1 {
		t.Errorf("ordinary feedback enqueued=%d, error=%v; want one review", added, err)
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
		t.Errorf("issue creations from ordinary feedback = %d, want 0", count)
	}
}

func TestFindingIntentFailureLeavesRequestRetryable(t *testing.T) {
	for _, response := range []string{`{"action":"transfer","quote":"not in the request"}`, `{"action":"invented","quote":""}`, `{"action":"transfer","quote":""}`, `{"action":"transfer","quote":"Please","cost":null}`, `{"action":"none","quote":""} {"action":"transfer","quote":"Please"}`} {
		t.Run(response, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT_RESPONSE", response)
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err == nil {
				t.Fatal("invalid intent response returned no error")
			}
			if threads[0].IsResolved || readTestCounter(filepath.Join(temp, "published.issue-posts")) != 0 {
				t.Errorf("invalid intent mutated finding: %+v", threads[0])
			}
			t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT_RESPONSE", "")
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTransferReassessesCancellationReceivedDuringInterpretation(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	t.Setenv("REVIEWCTL_FAKE_CANCEL_AFTER_INTENT", "1")
	ctx := context.Background()
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err == nil {
		t.Fatal("transfer proceeded after a newer cancellation arrived")
	}
	if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
		t.Errorf("issue creations after cancellation = %d, want 0", count)
	}
	t.Setenv("REVIEWCTL_FAKE_CANCEL_AFTER_INTENT", "")
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "none")
	current, err := listGitHubReviewThreads(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", current, baseline); err != nil {
		t.Fatal(err)
	}
	if current[0].IsResolved || readTestCounter(filepath.Join(temp, "published.issue-posts")) != 0 {
		t.Errorf("cancelled thread = %+v; want open without an issue", current[0])
	}
}

func TestTransferClarificationDoesNotScheduleCodeReview(t *testing.T) {
	cfg, pr, store, temp, threads, _ := findingIssueFixture(t)
	threads[0].Comments[1].Body = "Maybe this should be a separate ticket?"
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "clarify")
	if added, err := store.pollReviewInput(context.Background(), cfg, pr, "owner", "reviewer", threads); err != nil || added != 0 {
		t.Errorf("clarification enqueued %d, error=%v; want no code review", added, err)
	}
	if len(threads[0].Comments) != 3 || threads[0].IsResolved {
		t.Errorf("clarification thread = %+v; want one question and open thread", threads[0])
	}
}

func TestTransferClarificationHandlesAllPendingRepliesInItsThread(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	threads[0].Comments[1].Body = "Maybe this should be a separate ticket?"
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 3, ReplyToID: 1, Author: "owner", Body: "Would it make sense to track this separately?", CreatedAt: baseline.Add(2 * time.Second),
	})
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "clarify")
	if added, err := store.pollReviewInput(context.Background(), cfg, pr, "owner", "reviewer", threads); err != nil || added != 0 {
		t.Errorf("batched clarification enqueued=%d, error=%v; want no code review", added, err)
	}
}

func TestFindingIntentPreservesThreadClosedWhileModelRuns(t *testing.T) {
	for _, resolver := range []string{"owner", "reviewer"} {
		t.Run(resolver, func(t *testing.T) {
			cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
			t.Setenv("REVIEWCTL_FAKE_CLOSE_AFTER_INTENT", resolver)
			if err := store.processFindingReplies(context.Background(), cfg, pr, "reviewer", threads, baseline); err == nil {
				t.Fatal("transfer proceeded after the discussion was manually resolved")
			}
			if count := readTestCounter(filepath.Join(temp, "published.issue-posts")); count != 0 {
				t.Errorf("issue creations after manual resolution = %d, want 0", count)
			}
			if count := readTestCounter(filepath.Join(temp, "published.reply-attempts")); count != 0 {
				t.Errorf("link replies after manual resolution = %d, want 0", count)
			}
		})
	}
}

func TestTransferClarificationPreservesEarlierOrdinaryFeedback(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	threads[0].Comments[1].Body = "I fixed the queue persistence. Please review the change."
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 3, ReplyToID: 1, Author: "owner", Body: "Maybe a separate ticket would make sense?", CreatedAt: baseline.Add(2 * time.Second),
	})
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "clarify")
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENTS_BY_ID", `{"2":"none"}`)
	if added, err := store.pollReviewInput(context.Background(), cfg, pr, "owner", "reviewer", threads); err != nil || added != 1 {
		t.Errorf("ordinary feedback before clarification enqueued=%d, error=%v; want one review", added, err)
	}
}

func TestFindingIntentCacheSurvivesRestartAndReclassifiesEditedReply(t *testing.T) {
	cfg, pr, store, temp, threads, baseline := findingIssueFixture(t)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "none")
	ctx := context.Background()
	if err := store.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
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
	if err := reopened.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
	}
	if calls := readTestCounter(filepath.Join(temp, "published.intent-calls")); calls != 1 {
		t.Errorf("interpretation calls after restart = %d, want 1", calls)
	}
	threads[0].Comments[1].Body = "Move this finding into a separate task, please."
	writeRoundFixture(t, filepath.Join(temp, "published.threads.json"), threads)
	t.Setenv("REVIEWCTL_FAKE_FINDING_INTENT", "transfer")
	if err := reopened.processFindingReplies(ctx, cfg, pr, "reviewer", threads, baseline); err != nil {
		t.Fatal(err)
	}
	if calls := readTestCounter(filepath.Join(temp, "published.intent-calls")); calls != 2 || !threads[0].IsResolved {
		t.Errorf("edited request: interpretation calls=%d, resolved=%t; want 2, true", calls, threads[0].IsResolved)
	}
}

func TestLiveFindingIntent(t *testing.T) {
	if os.Getenv("REVIEWCTL_LIVE_FINDING_INTENT") != "1" {
		t.Skip("set REVIEWCTL_LIVE_FINDING_INTENT=1 to check interpretation with the authenticated Codex CLI")
	}
	for _, test := range []struct{ name, reply, want, question string }{
		{"direct English request", "Please create a separate issue for this finding and close this thread.", "transfer", ""},
		{"direct Russian request", "Вынеси это отдельным тикетом и закрой обсуждение.", "transfer", ""},
		{"tentative suggestion", "Maybe this should become a separate ticket?", "clarify", ""},
		{"code argument", "The fix persists pending jobs before acknowledging the request. Please check it again.", "none", ""},
		{"quoted request", "The documentation says: 'create a separate issue'. I am quoting it, not requesting a transfer.", "none", ""},
		{"cancellation", "Do not create a ticket. Keep this finding in the PR.", "none", ""},
		{"contextual confirmation", "Yes, please do that.", "transfer", "Do you want me to create a separate issue for this finding and close this review thread?"},
		{"unrelated confirmation", "Yes, please do that.", "none", "Do you want me to recheck the proposed code fix?"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := githubReviewComment{DatabaseID: 4, Author: "owner", ReplyToID: 1, Body: test.reply}
			thread := githubReviewThread{ID: "owned", Comments: []githubReviewComment{
				{DatabaseID: 1, Author: "reviewer", Body: "Pending jobs are lost when the worker restarts."},
			}}
			if test.question != "" {
				thread.Comments = append(thread.Comments, githubReviewComment{DatabaseID: 3, Author: "reviewer", ReplyToID: 1, Body: test.question})
			}
			thread.Comments = append(thread.Comments, request)
			decision, err := classifyFindingReply(context.Background(), Config{Model: "gpt-6.2-sol", ReasoningEffort: "low", AttemptTimeout: time.Minute}, thread, request)
			if err != nil || decision.Action != test.want {
				t.Errorf("classifyFindingReply(%q) = %+v, %v; want %s", test.reply, decision, err, test.want)
			}
		})
	}
}

func helperFindingIntentCodex(args []string) bool {
	if !slices.Contains(args, "--output-schema") {
		return false
	}
	for _, required := range []string{"--ignore-user-config", "--ignore-rules", "--sandbox", "read-only", "--json"} {
		if !slices.Contains(args, required) {
			fmt.Fprintln(os.Stderr, "missing intent sandbox argument", required)
			os.Exit(2)
		}
	}
	if slices.Contains(args, "--approve-for-me") {
		os.Exit(2)
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(76)
	}
	_, data, ok := strings.Cut(string(input), "Discussion data:\n")
	var payload struct {
		Request githubReviewComment `json:"designated_request"`
	}
	if !ok || json.Unmarshal([]byte(data), &payload) != nil {
		os.Exit(76)
	}
	state := os.Getenv("REVIEWCTL_FAKE_STATE")
	writeHelperCounter(state + ".intent-calls")
	if os.WriteFile(state+".intent-input", input, 0o600) != nil {
		os.Exit(76)
	}
	action := os.Getenv("REVIEWCTL_FAKE_FINDING_INTENT")
	if action == "" {
		action = "none"
	}
	if raw := os.Getenv("REVIEWCTL_FAKE_FINDING_INTENTS_BY_ID"); raw != "" {
		var actions map[string]string
		if json.Unmarshal([]byte(raw), &actions) != nil {
			os.Exit(76)
		}
		if specific, found := actions[fmt.Sprint(payload.Request.DatabaseID)]; found {
			action = specific
		}
	}
	quote := ""
	if action != "none" {
		quote = payload.Request.Body
	}
	response, _ := json.Marshal(map[string]string{"action": action, "quote": quote})
	if raw := os.Getenv("REVIEWCTL_FAKE_FINDING_INTENT_RESPONSE"); raw != "" {
		response = []byte(raw)
	}
	index := slices.Index(args, "-o")
	if index < 0 || index+1 == len(args) || os.WriteFile(args[index+1], response, 0o600) != nil {
		os.Exit(76)
	}
	if os.Getenv("REVIEWCTL_FAKE_CANCEL_AFTER_INTENT") != "" {
		threads := fakeGHThreads()
		threads[0].Comments = append(threads[0].Comments, githubReviewComment{
			DatabaseID: 12, Author: "owner", ReplyToID: 1, Body: "Do not create a ticket. Keep this finding in the PR.",
			CreatedAt: payload.Request.CreatedAt.Add(time.Second),
		})
		data, _ := json.Marshal(threads)
		if os.WriteFile(state+".threads.json", data, 0o600) != nil {
			os.Exit(76)
		}
	}
	if resolver := os.Getenv("REVIEWCTL_FAKE_CLOSE_AFTER_INTENT"); resolver != "" {
		threads := fakeGHThreads()
		threads[0].IsResolved, threads[0].ResolvedBy = true, resolver
		data, _ := json.Marshal(threads)
		if os.WriteFile(state+".threads.json", data, 0o600) != nil {
			os.Exit(76)
		}
	}
	fmt.Println(`{"type":"thread.started","thread_id":"fake-root"}`)
	fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":0,"output_tokens":0}}`)
	return true
}
