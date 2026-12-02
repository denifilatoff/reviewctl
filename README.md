# reviewctl

`reviewctl` is a local CLI that queues GitHub pull requests, uses Codex to analyze them, and publishes the reviews.

## Using ReviewCTL on a pull request

**To decline a finding, click Resolve conversation on its GitHub thread.** A comment is optional.
ReviewCTL treats a manual resolution as your decision on that finding. It leaves the thread closed and skips the
finding in later reviews, including their verdicts and summaries. Other findings on the PR remain active.

If you want the reviewer to reconsider a finding, leave the thread open and reply with your reasoning.
A new text reply from the PR author in an open ReviewCTL thread triggers a review, even on the same commit.
Replies received before the round starts are reviewed together. Reactions are ignored.

### Commands

Post the command as the entire text of a PR comment or a reply in a review thread. ReviewCTL reads commands on
its next poll and accepts them from accounts in the configured `trusted_authors` list.

| Command | What happens |
| --- | --- |
| `/reviewctl pause` | Pauses this PR. A running pass finishes and is saved. Publication and further passes wait. |
| `/reviewctl resume` | Resumes automation and handles pending pushes, replies or a saved review. With nothing pending, it waits for the next change. |
| `/reviewctl review` | Requests one full review of the current PR, even on the same commit. During a pause, it permits one review and leaves the PR paused afterward. |

### Move a finding to a separate issue

Reply in the finding's open ReviewCTL thread with a request such as "Please create a separate ticket for this finding
and close this discussion." No special command or exact wording is required. ReviewCTL interprets the request in its
discussion context and accepts it from human accounts in `trusted_authors`. A tentative suggestion such as "Maybe this
should be a separate ticket?" gets a clarification question. Confirm in the same thread to authorize the transfer.
Ordinary code arguments, quoted requests, bot replies, and other reviewers' threads do not authorize a transfer.
Each requested finding gets its own issue with the original finding text and links to the PR, discussion, and request.
ReviewCTL posts the issue link before resolving the thread. Transferred findings stay excluded from later reviews of
that PR, even if the thread is reopened. A transfer does not mark the defect as fixed or close the new issue.

Interpretation uses a separate Codex call with the configured model and reasoning effort, within `attempt_timeout`.
It works during a pause and does not start a code review. Decisions and their available usage/cost data are saved locally
so unchanged discussions do not repeatedly call the model. If interpretation fails, ReviewCTL reports
`finding_intent_failed`, leaves the thread open, and retries on a later poll. Codex must support `--output-schema`,
`--ignore-user-config`, `--ignore-rules`, and the `read-only` sandbox. The interpreter receives discussion text and has
no configured MCP servers; the controller owns GitHub writes. PR conversation requests are not interpreted as transfers.

ReviewCTL uses an enabled `Bug` issue type, then `Task` if `Bug` is unavailable. If neither is available, it uses an
existing `bug` label and says so in the thread. The GitHub account needs permission to create issues, set that
classification, reply to review comments, and resolve threads. If classification cannot be read or verified, or no
matching type or label exists, the transfer stops with `issue_transfer_failed` and leaves the thread open.

Interrupted transfers reuse the saved issue and recover its link reply before closing the thread. If creation returns
an uncertain result, ReviewCTL checks GitHub for its issue marker before trying anything else. If it finds no matching
issue, it reports `issue creation is uncertain` and leaves the thread open. Check the repository's issues first; ask
again in the thread only after confirming that no issue was created. This permits another creation attempt.

### Finding IDs and automatic resolution

ReviewCTL assigns each finding an ID such as `F3`. The number belongs to that finding for the life of the PR,
across commits and review rounds. Existing open ReviewCTL threads are linked to their IDs on migration.

Each new round checks the current PR diff and the open findings. When ReviewCTL verifies a fix, it resolves the
conversation without adding a reply and records the verification evidence and commit locally. If later changes bring the
same defect back, ReviewCTL can reopen a thread it previously closed and keep the same finding ID.
When a proposed fix is not accepted, ReviewCTL explains why in the existing thread and keeps it open. It skips an
equivalent explanation until discussion input or relevant evidence changes. New arguments receive a fresh assessment.

## Install

```shell
curl -fsSL https://raw.githubusercontent.com/denifilatoff/reviewctl/main/scripts/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
reviewctl --help
```

`reviewctl` requires authenticated GitHub CLI (`gh`), Codex CLI, and APM.
For review cost estimates, install [ccusage](https://ccusage.com/guide/) 20.0.19 or later within the 20.x series.
No telemetry collector is required.

See the [operations guide](docs/operations.md) to configure repositories and run `reviewctl` on macOS.

Live E2E reviews are restricted to the canonical
[reviewctl pull request 24](https://github.com/denifilatoff/reviewctl/pull/24).
