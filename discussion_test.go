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

func rejectedFixPublicationFixture(t *testing.T) (Config, PullRequest, *Store, string) {
	t.Helper()
	cfg, pr, store, temp := publicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_FINDING_REASON", "Always mode requires terminal stdin before the plugin can read cached credentials. Exclude that mode from the supported inputs.")
	t.Setenv("REVIEWCTL_FAKE_EVIDENCE_KEY", "always-requires-stdin")
	threads := fakeGHThreads()
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 2, ReplyToID: 1, Author: "reviewer", Body: "Fixed by signing in once with kubectl.",
	})
	raw, err := json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, pr, store, temp
}

func TestControllerExplainsRejectedFixWithoutRepeatingUnchangedEvidence(t *testing.T) {
	cfg, pr, store, temp := rejectedFixPublicationFixture(t)
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	threads := fakeGHThreads()
	if !first.Success || len(threads) != 1 || threads[0].IsResolved || len(threads[0].Comments) != 3 {
		t.Fatalf("rejected fix = %+v, threads=%+v; want an explanation and an open thread", first, threads)
	}
	if body := threads[0].Comments[2].Body; !strings.HasPrefix(body, os.Getenv("REVIEWCTL_FAKE_FINDING_REASON")) {
		t.Errorf("rejection reply = %q, want the verified explanation", body)
	}
	if err := store.Finish(ctx, first); err != nil {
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
	if _, err := reopened.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_FINDING_REASON", "Cached credentials do not bypass the terminal check for Always mode.")
	second := ProcessAttempt(ctx, cfg, reopened, pr)
	threads = fakeGHThreads()
	if !second.Success || len(threads[0].Comments) != 3 || threads[0].IsResolved {
		t.Fatalf("unchanged rejection after restart = %+v, threads=%+v; want no repeated explanation", second, threads)
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 1 {
		t.Errorf("reply POST attempts across unchanged reviews = %d, want 1", attempts)
	}
	if err := reopened.Finish(ctx, second); err != nil {
		t.Fatal(err)
	}
	threads[0].Comments = append(threads[0].Comments, githubReviewComment{
		DatabaseID: 4, ReplyToID: 1, Author: "reviewer", Body: "The plugin has a disk cache; why does it still need stdin?",
	})
	raw, err := json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	third := ProcessAttempt(ctx, cfg, reopened, pr)
	threads = fakeGHThreads()
	if !third.Success || len(threads[0].Comments) != 5 || threads[0].IsResolved {
		t.Errorf("new argument with unchanged evidence = %+v, threads=%+v; want another explanation and an open thread", third, threads)
	}
	if err := reopened.Finish(ctx, third); err != nil {
		t.Fatal(err)
	}
	threads[0].Comments[1].Body = "Fixed by changing the plugin's interactiveMode to IfAvailable."
	raw, err = json.Marshal(threads)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "published.threads.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	fourth := ProcessAttempt(ctx, cfg, reopened, pr)
	threads = fakeGHThreads()
	if !fourth.Success || len(threads[0].Comments) != 6 || threads[0].IsResolved {
		t.Errorf("edited earlier argument = %+v, threads=%+v; want a fresh explanation", fourth, threads)
	}
}

func TestControllerRecoversRejectedFixReplyWithoutDuplicate(t *testing.T) {
	cfg, pr, store, temp := rejectedFixPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("lost rejection reply response = %+v, want recoverable publication failure", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := ProcessAttempt(ctx, cfg, store, pr)
	threads := fakeGHThreads()
	if !second.Success || !second.Recovered || len(threads) != 1 || threads[0].IsResolved || len(threads[0].Comments) != 3 {
		t.Errorf("recovered rejection reply = %+v, threads=%+v; want one explanation and an open thread", second, threads)
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 1 {
		t.Errorf("rejection reply POST attempts = %d, want 1", attempts)
	}
}

func TestControllerRetainsCodeFixExplanationAfterRejectedDelivery(t *testing.T) {
	cfg, pr, store, temp := publicationFixture(t)
	ctx := context.Background()
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	input, err := store.prepareFindingPass(ctx, findingTestAttempt(t, 1, 1, "old-head"), fakeGHThreads(), "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	input.Registry.Findings[0].EvidenceKey = "before-fix"
	raw, err := json.Marshal(input.Registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE finding_registries SET payload = ? WHERE pr_url = ?`, raw, pr.URL); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_EVIDENCE_KEY", "after-attempted-fix")
	t.Setenv("REVIEWCTL_FAKE_FINDING_REASON", "The attempted fix still leaves the supported input unchecked.")
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "1")
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "draft_rejected" {
		t.Fatalf("rejected explanation = %+v, want draft_rejected", first)
	}
	if err := store.Finish(ctx, first); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_REJECT_REPLY", "")
	second := ProcessAttempt(ctx, cfg, store, pr)
	threads := fakeGHThreads()
	if !second.Success || second.Recovered || len(threads) != 1 || threads[0].IsResolved || len(threads[0].Comments) != 2 {
		t.Fatalf("fresh assessment after rejected delivery = %+v, threads=%+v; want one delivered explanation", second, threads)
	}
	if err := store.Finish(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMany(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	third := ProcessAttempt(ctx, cfg, store, pr)
	threads = fakeGHThreads()
	if !third.Success || len(threads[0].Comments) != 2 || threads[0].IsResolved {
		t.Errorf("unchanged assessment after delivered explanation = %+v, threads=%+v; want no repeated reply", third, threads)
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 2 {
		t.Errorf("explanation POST attempts = %d, want one rejected and one successful attempt", attempts)
	}
}

func TestControllerSkipsRejectedFixReplyAfterManualResolution(t *testing.T) {
	cfg, pr, store, temp := rejectedFixPublicationFixture(t)
	t.Setenv("REVIEWCTL_FAKE_LOST_POST_RESPONSE", "1")
	ctx := context.Background()
	first := ProcessAttempt(ctx, cfg, store, pr)
	if first.Success || first.ErrorCode != "publication_failed" {
		t.Fatalf("interrupted rejection review = %+v, want recoverable publication failure", first)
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
		t.Fatalf("retry after manual resolution = %+v, want no rejection reply", result)
	}
	if attempts := readTestCounter(filepath.Join(temp, "published.reply-attempts")); attempts != 0 {
		t.Errorf("reply POST attempts after manual resolution = %d, want 0", attempts)
	}
	input, err := store.prepareFindingPass(ctx, result, fakeGHThreads(), "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if entry := input.Registry.byID("F1"); entry == nil || !entry.declined() {
		t.Errorf("manually resolved finding = %+v, want excluded finding", entry)
	}
}

func TestControllerDefersRejectedFixReplyAfterNewArgument(t *testing.T) {
	for _, author := range []string{"human", "reviewer"} {
		t.Run(author, func(t *testing.T) {
			cfg, pr, store, _ := rejectedFixPublicationFixture(t)
			t.Setenv("REVIEWCTL_FAKE_HUMAN_REPLY_AFTER_REPLY", "1")
			t.Setenv("REVIEWCTL_FAKE_HUMAN_REPLY_AUTHOR", author)
			result := ProcessAttempt(context.Background(), cfg, store, pr)
			threads := fakeGHThreads()
			if !result.Success || len(result.DiscussionOutcomes) != 0 || len(threads) != 1 ||
				threads[0].IsResolved || len(threads[0].Comments) != 4 {
				t.Errorf("new argument during delivery = %+v, threads=%+v; want an open thread and deferred assessment", result, threads)
			}
			input, err := store.prepareFindingPass(context.Background(), result, threads, "reviewer")
			if err != nil {
				t.Fatal(err)
			}
			if keys := input.Registry.byID("F1").ReportedDiscrepancies; len(keys) != 0 {
				t.Errorf("delivered explanations = %v, want no acknowledgement of a superseded assessment", keys)
			}
		})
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
