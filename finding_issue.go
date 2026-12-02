package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

type findingIssueTransfer struct {
	RequestID        int64  `json:"request_id"`
	CreateAttempted  bool   `json:"create_attempted,omitempty"`
	ResolveAttempted bool   `json:"resolve_attempted,omitempty"`
	Number           int64  `json:"number,omitempty"`
	URL              string `json:"url,omitempty"`
	Type             string `json:"type,omitempty"`
	Label            string `json:"label,omitempty"`
	Completed        bool   `json:"completed,omitempty"`
}

type findingIssue struct {
	Number      int64                   `json:"number"`
	URL         string                  `json:"html_url"`
	Body        string                  `json:"body"`
	User        struct{ Login string }  `json:"user"`
	Type        *struct{ Name string }  `json:"type"`
	Labels      []struct{ Name string } `json:"labels"`
	PullRequest any                     `json:"pull_request"`
}

func latestFindingReply(cfg Config, thread githubReviewThread, baseline time.Time) githubReviewComment {
	var request githubReviewComment
	if len(thread.Comments) == 0 {
		return request
	}
	for _, comment := range thread.Comments[1:] {
		if comment.DatabaseID > request.DatabaseID && comment.ReplyToID == thread.Comments[0].DatabaseID &&
			comment.CreatedAt.After(baseline) && humanFindingReply(comment.Body, comment.Author) &&
			isTrustedGitHubAuthor(cfg, comment.Author) {
			request = comment
		}
	}
	return request
}

func (s *Store) saveIssueTransfer(ctx context.Context, pr PullRequest, thread string, transfer findingIssueTransfer) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	registry, err := readFindingRegistry(ctx, tx, pr)
	if err != nil {
		return err
	}
	entry := registry.byThread(thread)
	if entry == nil {
		return fmt.Errorf("finding for thread %s is missing from the registry", thread)
	}
	entry.IssueTransfer = &transfer
	if err := writeFindingRegistry(ctx, tx, pr, registry); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) processFindingReplies(ctx context.Context, cfg Config, pr PullRequest, login string,
	threads []githubReviewThread, baseline time.Time,
) error {
	if !cfg.Publish {
		return nil
	}
	login = normalizeGitHubLogin(login)
	for i, thread := range threads {
		request := latestFindingReply(cfg, thread, baseline)
		if request.DatabaseID == 0 || !controllerFindingThread(pr, login, thread) {
			continue
		}
		input, err := s.prepareFindingPass(ctx, Attempt{PullRequest: pr}, threads, login)
		if err != nil {
			return err
		}
		entry := input.Registry.byThread(thread.ID)
		if thread.IsResolved && entry == nil {
			continue
		}
		if entry == nil {
			return fail("issue_transfer_failed", "thread %s has no registered finding; restore the finding registry before transferring it", thread.ID)
		}
		if entry.IssueTransfer != nil && entry.IssueTransfer.Completed {
			if err := s.markFindingRepliesHandled(ctx, cfg, pr, login, thread, request, baseline, "transfer"); err != nil {
				return err
			}
			continue
		}
		if thread.IsResolved && (entry.IssueTransfer == nil || !entry.IssueTransfer.ResolveAttempted || normalizeGitHubLogin(thread.ResolvedBy) != login) {
			continue
		}
		decision, key, err := s.findingReplyDecision(ctx, cfg, pr, login, thread, request)
		if err != nil {
			return fail("finding_intent_failed", "interpret reply %d in thread %s: %v", request.DatabaseID, thread.ID, err)
		}
		if decision.Action == "none" {
			continue
		}
		if decision.Action == "clarify" {
			current, err := clarifyFindingTransfer(ctx, cfg, pr, login, thread, request, key)
			if err != nil {
				return err
			}
			threads[i] = current
			if err := s.markFindingRepliesHandled(ctx, cfg, pr, login, thread, request, baseline, "clarify"); err != nil {
				return err
			}
			continue
		}
		current, err := s.transferFinding(ctx, cfg, pr, login, thread, request, *entry)
		if err != nil {
			return fail("issue_transfer_failed", "transfer finding %s from %s: %v", entry.ID, entry.Thread.URL, err)
		}
		threads[i] = current
		if err := s.markFindingRepliesHandled(ctx, cfg, pr, login, thread, request, baseline, "transfer"); err != nil {
			return err
		}
	}
	return nil
}

func transferMarker(pr PullRequest, rootID int64) string {
	return fmt.Sprintf("<!-- reviewctl:issue-transfer:%s#%d:%d -->", pr.Repository, pr.Number, rootID)
}

func readTransferThread(ctx context.Context, cfg Config, pr PullRequest, login string, before githubReviewThread,
	request githubReviewComment,
) (githubReviewThread, error) {
	thread, err := readGitHubReviewThread(ctx, before.ID)
	if err != nil {
		return thread, err
	}
	if !controllerFindingThread(pr, login, thread) || thread.Comments[0] != before.Comments[0] {
		return thread, fmt.Errorf("finding thread changed; retry with its current content")
	}
	if thread.IsResolved != before.IsResolved || normalizeGitHubLogin(thread.ResolvedBy) != normalizeGitHubLogin(before.ResolvedBy) {
		return thread, fmt.Errorf("discussion resolution changed after interpretation; reassess before writing")
	}
	if findingReplyFingerprint(thread, request, login) != findingReplyFingerprint(before, request, login) {
		return thread, fmt.Errorf("discussion changed after interpretation; reassess the latest replies before transferring")
	}
	for _, comment := range thread.Comments {
		if comment == request && isTrustedGitHubAuthor(cfg, comment.Author) {
			return thread, nil
		}
	}
	return thread, fmt.Errorf("transfer request %d changed or was removed; reply again if you still want a separate issue", request.DatabaseID)
}

func (s *Store) transferFinding(ctx context.Context, cfg Config, pr PullRequest, login string,
	before githubReviewThread, request githubReviewComment, entry findingRecord,
) (githubReviewThread, error) {
	current, err := readTransferThread(ctx, cfg, pr, login, before, request)
	if err != nil {
		return current, err
	}
	transfer := findingIssueTransfer{RequestID: request.DatabaseID}
	if entry.IssueTransfer != nil {
		transfer = *entry.IssueTransfer
	}
	marker := transferMarker(pr, before.Comments[0].DatabaseID)
	if transfer.Number == 0 {
		issue, err := recoverFindingIssue(ctx, pr, login, marker)
		if err != nil {
			return current, err
		}
		if issue == nil {
			if transfer.CreateAttempted && transfer.RequestID == request.DatabaseID {
				return current, fmt.Errorf("issue creation is uncertain; check %s/issues before asking again to permit another creation attempt", strings.TrimSuffix(pr.URL, fmt.Sprintf("/pull/%d", pr.Number)))
			}
			transfer.Type, transfer.Label, err = findingIssueClassification(ctx, pr)
			if err != nil {
				return current, err
			}
			if _, err := resolvePublicationTarget(ctx, cfg, pr, ""); err != nil {
				return current, err
			}
			if current, err = readTransferThread(ctx, cfg, pr, login, before, request); err != nil {
				return current, err
			}
			transfer.RequestID, transfer.CreateAttempted = request.DatabaseID, true
			if err := s.saveIssueTransfer(ctx, pr, before.ID, transfer); err != nil {
				return current, err
			}
			body := fmt.Sprintf("Follow up on finding %s from [PR #%d](%s), moved to a separate issue at @%s's request.\n\n[Original discussion](%s) · [Transfer request](%s#discussion_r%d)\n\n%s\n\n%s",
				entry.ID, pr.Number, pr.URL, request.Author, entry.Thread.URL, pr.URL, request.DatabaseID,
				strings.TrimSpace(strings.ReplaceAll(before.Comments[0].Body, findingMarker(entry.ID), "")), marker)
			payload := map[string]any{"title": entry.Title, "body": body}
			if transfer.Type != "" {
				payload["type"] = transfer.Type
			}
			if transfer.Label != "" {
				payload["labels"] = []string{transfer.Label}
			}
			issue = &findingIssue{}
			if err := githubJSON(ctx, []string{"--method", "POST", "repos/" + pr.Repository + "/issues"}, payload, issue); err != nil {
				return current, err
			}
		}
		if err := validateFindingIssue(*issue, pr, login, marker); err != nil {
			return current, err
		}
		transfer.Number, transfer.URL = issue.Number, issue.URL
		if err := s.saveIssueTransfer(ctx, pr, before.ID, transfer); err != nil {
			return current, err
		}
	}
	var issue findingIssue
	if err := githubJSON(ctx, []string{fmt.Sprintf("repos/%s/issues/%d", pr.Repository, transfer.Number)}, nil, &issue); err != nil {
		return current, err
	}
	if err := validateFindingIssue(issue, pr, login, marker); err != nil {
		return current, err
	}
	if transfer.Type != "" && (issue.Type == nil || issue.Type.Name != transfer.Type) {
		return current, fmt.Errorf("issue %s is missing type %q; set it on GitHub before retrying", issue.URL, transfer.Type)
	}
	if transfer.Label != "" {
		found := false
		for _, label := range issue.Labels {
			found = found || label.Name == transfer.Label
		}
		if !found {
			return current, fmt.Errorf("issue %s is missing label %q; set it on GitHub before retrying", issue.URL, transfer.Label)
		}
	}
	if _, err := resolvePublicationTarget(ctx, cfg, pr, ""); err != nil {
		return current, err
	}
	current, err = readTransferThread(ctx, cfg, pr, login, before, request)
	if err != nil {
		return current, err
	}
	replyBody := fmt.Sprintf("Moved %s to %s at the user's request. Further work is tracked there; this finding is excluded from subsequent reviews of this PR.\n\n%s",
		entry.ID, issue.URL, marker)
	if transfer.Type == "" && transfer.Label != "" {
		replyBody = strings.TrimSuffix(replyBody, "\n\n"+marker) + fmt.Sprintf(" Used the `%s` label because no matching issue type is available.\n\n%s", transfer.Label, marker)
	}
	hasReply := false
	for _, comment := range current.Comments[1:] {
		if normalizeGitHubLogin(comment.Author) == login && comment.ReplyToID == before.Comments[0].DatabaseID && comment.Body == replyBody {
			hasReply = true
		}
	}
	if !hasReply {
		endpoint := fmt.Sprintf("repos/%s/pulls/%d/comments/%d/replies", pr.Repository, pr.Number, before.Comments[0].DatabaseID)
		if err := githubJSON(ctx, []string{"--method", "POST", endpoint}, map[string]string{"body": replyBody}, nil); err != nil {
			return current, err
		}
		current, err = readTransferThread(ctx, cfg, pr, login, before, request)
		if err != nil {
			return current, err
		}
		found := false
		for _, comment := range current.Comments[1:] {
			found = found || normalizeGitHubLogin(comment.Author) == login && comment.Body == replyBody &&
				comment.ReplyToID == before.Comments[0].DatabaseID
		}
		if !found {
			return current, fmt.Errorf("issue link readback did not match in thread %s; retry delivery", before.ID)
		}
	}
	if !current.IsResolved {
		if _, err := resolvePublicationTarget(ctx, cfg, pr, ""); err != nil {
			return current, err
		}
		payload := map[string]any{"query": `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}`,
			"variables": map[string]string{"id": before.ID}}
		transfer.ResolveAttempted = true
		if err := s.saveIssueTransfer(ctx, pr, before.ID, transfer); err != nil {
			return current, err
		}
		var response struct{ Errors []struct{ Message string } }
		if err := githubJSON(ctx, []string{"graphql"}, payload, &response); err != nil {
			return current, err
		}
		if len(response.Errors) != 0 {
			return current, fmt.Errorf("resolve thread %s: %s", before.ID, response.Errors[0].Message)
		}
		expected := before
		expected.IsResolved, expected.ResolvedBy = true, login
		current, err = readTransferThread(ctx, cfg, pr, login, expected, request)
		if err != nil {
			return current, err
		}
	}
	transfer.Completed = true
	return current, s.saveIssueTransfer(ctx, pr, before.ID, transfer)
}

func validateFindingIssue(issue findingIssue, pr PullRequest, login, marker string) error {
	want := fmt.Sprintf("https://github.com/%s/issues/%d", pr.Repository, issue.Number)
	if issue.Number <= 0 || issue.URL != want || issue.PullRequest != nil ||
		normalizeGitHubLogin(issue.User.Login) != login || !strings.HasSuffix(issue.Body, marker) {
		return fmt.Errorf("GitHub issue does not match the repository, author, and finding marker; inspect %s before retrying", want)
	}
	return nil
}

func recoverFindingIssue(ctx context.Context, pr PullRequest, login, marker string) (*findingIssue, error) {
	endpoint := "repos/" + pr.Repository + "/issues?state=all&per_page=100&creator=" + url.QueryEscape(login)
	var pages [][]findingIssue
	if err := githubJSON(ctx, []string{endpoint, "--paginate", "--slurp"}, nil, &pages); err != nil {
		return nil, err
	}
	var found *findingIssue
	for _, page := range pages {
		for _, issue := range page {
			if !strings.HasSuffix(issue.Body, marker) || issue.PullRequest != nil {
				continue
			}
			if err := validateFindingIssue(issue, pr, login, marker); err != nil {
				return nil, err
			}
			if found != nil {
				return nil, fmt.Errorf("multiple issues match the finding marker; reconcile %s and %s before retrying", found.URL, issue.URL)
			}
			found = &issue
		}
	}
	return found, nil
}

func findingIssueClassification(ctx context.Context, pr PullRequest) (string, string, error) {
	var types []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"is_enabled"`
	}
	err := githubJSON(ctx, []string{"repos/" + pr.Repository + "/issue-types"}, nil, &types)
	if err != nil {
		var apiError *githubAPIError
		if !errors.As(err, &apiError) || apiError.Status != 404 {
			return "", "", err
		}
		if err := githubJSON(ctx, []string{"repos/" + pr.Repository}, nil, nil); err != nil {
			return "", "", err
		}
	}
	for _, name := range []string{"Bug", "Task"} {
		for _, kind := range types {
			if kind.Enabled && strings.EqualFold(kind.Name, name) {
				return kind.Name, "", nil
			}
		}
	}
	var pages [][]struct{ Name string }
	if err := githubJSON(ctx, []string{"repos/" + pr.Repository + "/labels?per_page=100", "--paginate", "--slurp"}, nil, &pages); err != nil {
		return "", "", err
	}
	for _, page := range pages {
		for _, label := range page {
			if strings.EqualFold(label.Name, "bug") {
				return "", label.Name, nil
			}
		}
	}
	return "", "", fmt.Errorf("repository %s has no enabled Bug or Task issue type or existing bug label; configure a matching classification before retrying", pr.Repository)
}
