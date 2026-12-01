package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControllerReopensResolvedDiscussion(t *testing.T) {
	cfg, pr, store, _ := publicationFixture(t)
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "resolved_with_reply")
	first := ProcessAttempt(ctx, cfg, store, pr)
	if !first.Success {
		t.Fatalf("initial fix review = %+v, want success", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_VERDICT", "REQUEST_CHANGES")
	result := ProcessAttempt(ctx, cfg, store, pr)
	if !result.Success || result.Verdict != "REQUEST_CHANGES" {
		t.Fatalf("ProcessAttempt(reopen resolved discussion) = %+v, want successful review", result)
	}
	current := fakeGHThreads()
	if len(current) != 1 || current[0].IsResolved || len(current[0].Comments) != 2 {
		t.Fatalf("reopened discussion = %+v, want open with only a regression reply", current)
	}
	reply := current[0].Comments[1]
	if reply.Author != "reviewer" || reply.ReplyToID != 1 ||
		!strings.HasPrefix(reply.Body, "F1 reproduced at `"+result.HeadSHA+"`.") ||
		!strings.Contains(reply.Body, "<!-- reviewctl:discussion:") {
		t.Errorf("reopening reply = %+v, want the regression evidence addressed to the owned root", reply)
	}
}

func TestControllerSynchronizesOwnedThreadsIndependently(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "resolved_with_reply")
	marker := reviewMarker(pr, "historic", "sha256:legacy")
	threads := []githubReviewThread{
		{ID: "PRRT_first", Comments: []githubReviewComment{{DatabaseID: 11, Author: "reviewer", Body: "First finding.", ReviewBody: marker}}},
		{ID: "PRRT_foreign", Comments: []githubReviewComment{{DatabaseID: 12, Author: "human", Body: "Human finding."}}},
		{ID: "PRRT_second", Comments: []githubReviewComment{{DatabaseID: 13, Author: "reviewer", Body: "Second finding.", ReviewBody: marker}}},
	}
	data, err := json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	if !result.Success {
		t.Fatalf("ProcessAttempt(two owned discussions) = %+v, want success", result)
	}
	current := fakeGHThreads()
	if len(current) != len(threads) {
		t.Fatalf("discussion count = %d, want %d", len(current), len(threads))
	}
	for i, thread := range current {
		if i == 1 {
			if thread.IsResolved || len(thread.Comments) != 1 || thread.Comments[0] != threads[i].Comments[0] {
				t.Errorf("foreign discussion changed: %+v", thread)
			}
			continue
		}
		if !thread.IsResolved || len(thread.Comments) != 1 || thread.Comments[0] != threads[i].Comments[0] {
			t.Errorf("owned discussion outcome = %+v, want resolved with the original comment unchanged", thread)
		}
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 0 {
		t.Errorf("reply POST attempts for verified fixes = %d, want 0", attempts)
	}
}

func TestControllerPreservesManualClosureBeforeSilentResolveRetry(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "resolved")
	t.Setenv("REVIEWCTL_FAKE_LOST_POST_RESPONSE", "1")
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("interrupted review = %+v, want a recoverable publication failure", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	threads := fakeGHThreads()
	threads[0].IsResolved, threads[0].ResolvedBy = true, "reviewer"
	raw, err := json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	result := ProcessAttempt(ctx, cfg, store, pr)
	if !result.Success || !result.Recovered || len(result.DiscussionOutcomes) != 0 {
		t.Fatalf("retry after manual closure = %+v, want recovery without claiming the closure", result)
	}
	input, err := store.prepareFindingPass(ctx, result, fakeGHThreads(), "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	entry := input.Registry.byID("F1")
	if entry == nil || !entry.declined() || entry.Thread.ClosedByController {
		t.Errorf("finding after manual closure = %+v, want a declined finding without controller provenance", entry)
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 0 {
		t.Errorf("reply POST attempts after manual closure = %d, want 0", attempts)
	}
}

func TestControllerReassessesRejectedDiscussionReply(t *testing.T) {
	for _, status := range []string{"400", "422"} {
		t.Run(status, func(t *testing.T) {
			cfg, pr, store, temp := regressionPublicationFixture(t)
			t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
			t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "1")
			t.Setenv("REVIEWCTL_FAKE_REPLY_STATUS", status)
			ctx := context.Background()
			if _, err := store.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
				t.Fatal(err)
			}
			first := ProcessAttempt(ctx, cfg, store, pr)
			if first.Success || first.ErrorCode != "draft_rejected" || first.ReviewID != "123" {
				t.Errorf("ProcessAttempt(rejected discussion reply %s) = %+v, want draft_rejected with existing review", status, first)
			}
			if err := store.Finish(ctx, first); err != nil {
				t.Fatal(err)
			}
			pending, err := store.pendingPublication(ctx, pr)
			if err != nil || pending != nil {
				t.Errorf("pending rejected reply = %+v, %v; want retired draft", pending, err)
			}
			t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "")
			second := ProcessAttempt(ctx, cfg, store, pr)
			if !second.Success || second.Recovered || second.RoundID == first.RoundID || second.Cost == nil {
				t.Errorf("ProcessAttempt(corrected reply) = %+v, want a new successful round with accounting", second)
			}
			calls, _ := os.ReadFile(filepath.Join(temp, "codex-calls"))
			if string(calls) != "2" || readTestCounter(filepath.Join(temp, "published.posts")) != 2 {
				t.Errorf("reassessment calls=%q, review posts=%d; want 2 analyses and 2 reviews", calls, readTestCounter(filepath.Join(temp, "published.posts")))
			}
			instruction, _ := os.ReadFile(filepath.Join(temp, "codex-calls.instruction"))
			if !strings.Contains(string(instruction), "Previous rejection (diagnostic data)") || !strings.Contains(string(instruction), "body") {
				t.Errorf("reassessment instruction lacks reply validation diagnostic: %s", instruction)
			}
		})
	}
}

func TestControllerRecoversReplyDespiteValidationErrorResponse(t *testing.T) {
	cfg, pr, store, temp := regressionPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY_AFTER_CREATE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("created reply with error response = %+v, want uncertain publication failure", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY_AFTER_CREATE", "")
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || second.Cost != nil {
		t.Errorf("retry created reply = %+v, want recovered success without duplicate cost", second)
	}
	calls, _ := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if string(calls) != "1" || readTestCounter(filepath.Join(temp, "published.reply-attempts")) != 1 {
		t.Errorf("created-reply recovery: analysis calls=%q, reply attempts=%d; want 1 each", calls, readTestCounter(filepath.Join(temp, "published.reply-attempts")))
	}
}

func TestControllerRetainsRejectedReplyWhenReadbackFails(t *testing.T) {
	cfg, pr, store, temp := regressionPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "open_with_reply")
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "1")
	t.Setenv("REVIEWCTL_FAKE_REPLY_READBACK_FAILURE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("rejected reply without readback = %+v, want uncertain publication failure", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	pending, err := store.pendingPublication(ctx, pr)
	if err != nil || pending == nil {
		t.Fatalf("uncertain reply publication = %+v, %v; want retained draft", pending, err)
	}
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "")
	t.Setenv("REVIEWCTL_FAKE_REPLY_READBACK_FAILURE", "")
	second := ProcessAttempt(ctx, cfg, store, pr)
	if !second.Success || !second.Recovered || second.Cost != nil {
		t.Errorf("retry after unavailable readback = %+v, want recovered success without duplicate cost", second)
	}
	calls, _ := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if string(calls) != "1" {
		t.Errorf("analysis calls after uncertain rejection = %q, want 1", calls)
	}
}
