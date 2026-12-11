# reviewctl operations

`reviewctl` queues GitHub pull requests locally and uses Codex during `run`. It stores configuration and state in your
user directories.

## Install

Install the native macOS or Linux release. The installer verifies the downloaded binary against `SHA256SUMS` and writes
`reviewctl` to `~/.local/bin` by default.

```shell
curl -fsSL https://raw.githubusercontent.com/denifilatoff/reviewctl/main/scripts/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
reviewctl --help
```

Install authenticated [GitHub CLI](https://cli.github.com/), Codex CLI, and APM before running reviews.

## Initialize and configure

Create the configuration file and SQLite state database. `init` preserves an existing configuration file.

```shell
reviewctl init
```

The default configuration path is `~/.config/reviewctl/config.yaml`. Set `XDG_CONFIG_HOME` before a command to use
`$XDG_CONFIG_HOME/reviewctl/config.yaml` instead. The state database defaults to
`~/.local/state/reviewctl/reviewctl.db`; `XDG_STATE_HOME` changes that location.

Replace the initial configuration with your trusted authors and repositories. `publish: false` keeps `run` from
publishing reviews.

```yaml
harness: codex
publish: false
attempt_timeout: 1h

trusted_authors:
  - <github-login>

repositories:
  - provider: github
    repository: <owner>/<repository-one>
  - provider: github
    repository: <owner>/<repository-two>
```

Only `github` and `codex` are valid values. `attempt_timeout` is optional, defaults to `1h`, and must be greater than
zero and no more than `24h`. `trusted_authors` applies to every configured repository. Only pull requests from those
GitHub logins may reach Codex.

## Model and review cost

ReviewCTL runs every review with `gpt-6.1-terra`, `high` reasoning effort, and the `default` grade. Reviewers cover the six
highest-priority applicable axes: three individually and three with one combined reviewer, at most four axis reviewers.
Fewer applicable axes need fewer reviewers. Measurement and independent verification use separate subagents as needed.
When the skill reports a material coverage gap, the attempt fails with `receipt_invalid` and stays queued.
`model` and `reasoning_effort` default to `gpt-6.2-sol` and `medium`. They configure reply-intent interpretation
during repository discovery. Replies first interpreted during a review attempt use the fixed review profile,
regardless of these settings.
History records the requested model and effort and the values from session logs.

ReviewCTL asks reviewers to focus new findings on concrete consequences and omit cosmetic nits, personal preferences,
optional refactors, and speculative hardening. Questions must help establish a material defect. Feedback uses a calm,
collegial tone and explains the condition, consequence, and practical remedy. Independent verification, severity rules,
and handling of prior findings still apply. Reviewers assess the stated contract and respect scope limitations explained
by the author in discussion. They do not demand support for scenarios outside that contract. A contradiction with an
explicit documented promise or a defect in supported use can still be reported.

Install [ccusage](https://ccusage.com/guide/) version 20.0.19 or newer within 20.x and put it on the same `PATH` as
`reviewctl`. Cost estimation uses `ccusage codex session --json --no-offline`, with only the review's session logs
and their native descendants copied into a temporary directory. No telemetry setup is needed. Codex runs are no
longer ephemeral: logs remain in the normal Codex home, which may contain review source and prompts. Temporary
accounting copies are removed after calculation. Do not remove active logs before the review finishes.

After the model finishes, the controller includes a signature as the last line of the initial GitHub review body:

```markdown
<sub>🤖 gpt-6.1-terra high in=12k cached=40k out=3k usd=0.083</sub>
```

The primary session supplies the model and reasoning effort. The token counts and estimated cost cover the review
run, including its native subagents. `in` excludes cache reads, `cached` counts cache reads, and `out` includes
reasoning tokens. The signature rounds token counts to the nearest thousand and adds `k`.
It rounds `usd` to two significant digits.
It omits unavailable fields and skips the signature when the observed model is unavailable. Local history
keeps the full estimate.

The cost estimates equivalent API usage. It does not represent a subscription charge or a billing statement.
Prices come from ccusage's catalog. Catalog lag and ccusage's pricing fallbacks can affect the estimate.

Missing ccusage, unreadable or incomplete logs, model-attribution fallbacks, warnings, or invalid reports produce
an unavailable estimate. The signature omits cost and unverified token counts, and review publication still succeeds.
Accounting has a separate 30-second timeout after Codex exits. `reviewctl --json status` exposes session IDs,
calculator version, calculation time, the report, and any accounting error. `doctor` does not check prices.

## Review publication and retries

Codex prepares a short summary and reports which findings still apply at the reviewed SHA. ReviewCTL assigns each
finding a stable ID such as `F3` within its PR and saves the verified report and evidence before publishing. Each round
has its own publication marker, so a new round on the same commit can publish a new result. After
`publication_failed`, the next `run` resumes the saved round and recovers the existing review when GitHub already
accepted it.

`receipt_invalid` means the model returned an invalid draft or finding report. The PR stays queued, and the next
analysis of the same head receives the validation error. Every finding in the current report requires an assessment.
Previously recorded open findings also require one when the [origin policy](architecture.md#trust-and-publication)
admits them for publication, including findings published only in a review summary. A redundant inline comment for
an already published finding is omitted without
discarding its assessment or independent new findings.

ReviewCTL links existing open findings to their original discussions. It closes an owned discussion after a verified
fix without posting a confirmation reply and records the evidence and verification SHA locally. If a finding regresses,
ReviewCTL can reopen a discussion that it closed and reply with the regression evidence.
When a fix is not accepted, ReviewCTL replies in the existing open thread with the remaining problem and why the fix
does not address it. It records the explanation's evidence and the discussion comments it assessed. Unchanged evidence
and reworded reasons do not generate repeated replies; new arguments, edited replies, or new relevant fix evidence can.
A manual resolution declines the finding, with or without a reply. Later rounds skip it. ReviewCTL also
respects resolved threads whose closure origin is unknown. The registry retains earlier evidence and IDs.
Reviewers receive the text and replies of declined discussions, including legacy threads and other reviewers' resolved
threads. They compare new candidates by meaning and respect agreed scope limits across the PR. Rewording a declined
concern or moving it to another line does not make it a new finding; an independent defect can still be reported.

`draft_rejected` means GitHub returned a request validation error and readback confirmed that the review or discussion
reply was not created. ReviewCTL retires that plan and supplies the validation error to the next Codex attempt for
correction. If the review was already published when GitHub rejected a discussion reply, ReviewCTL keeps that review
and queues a fresh round.
Setup failures leave this diagnostic available until the next Codex invocation. Later analyses do not receive it.
If readback is unavailable, or the matching reply already exists, the plan remains saved for marker recovery.

`review_dismissed` reports that GitHub dismissed the marked review for the current head. Inspect its dismissal reason
on GitHub. A newer PR head is assessed independently.

A publication saved by an older ReviewCTL version can still report `review_conflict` if its reassessment found new
findings or a different verdict for a head that already had a published review. The new draft and accounting remain saved; ReviewCTL keeps the PR queued and reports the existing
review URL. Repeated runs retain the conflict without invoking Codex or recording its original usage again.

Inspect the existing review and export the retained draft for manual assessment. For example, with SQLite's CLI:

```sh
sqlite3 -readonly "${XDG_STATE_HOME:-$HOME/.local/state}/reviewctl/reviewctl.db" \
  "SELECT json_extract(payload, '$.Draft') FROM review_publications \
   WHERE provider = 'github' AND repository = 'owner/repository' AND change_number = 123;"
```

Replace the repository and PR number with the reported target. Complete the assessment on GitHub as appropriate.
Automatic processing of this PR resumes when its head changes; other queued PRs continue normally. A new head retires
the obsolete draft after recording its accounting. Do not remove the saved publication to bypass this check.

If a push arrives before publication, ReviewCTL keeps the completed pass and reviews the change to the latest head in
the same round. After five catch-up passes, further drift produces a `COMMENT` on the last reviewed commit. The comment
identifies both that commit and the head observed after the pass. If GitHub rejects the request with inline comments, ReviewCTL
checks for the round marker before retrying with the affected findings and locations in the review body.
An earlier pass appears in history as `catch_up` with the message “A push arrived before publication. The completed
pass is saved for catch-up.” The round publishes one result.

Review and reply markers let a retry recover a successful request whose response was lost. `discussion_changed`
retains the PR for reassessment when a human reply or state change invalidates a saved discussion action. Check the
reported PR in GitHub, then allow the next scheduled `run` to reassess it.

ReviewCTL checks the discussion snapshot before submitting a new review. Once GitHub accepts a round's review,
delivery can resume after a push. Thread ownership, current state, and reply readback still govern each write.
A newer head or eligible author reply during delivery queues another round. A pause at a pass boundary saves the
pass and holds both catch-up and publication until the round can continue.

`review_changed` means the saved review's marker is missing or its body changed after publication and the PR has a
newer head. The existing review remains on GitHub, and the next run can assess the newer head in a fresh round.

ReviewCTL reads every page of threads and replies to build a complete discussion snapshot. If a read returns
`github_failed` with `GitHub returned an incomplete page`, `GitHub repeated a pagination cursor`, or
`GitHub returned no cursor for the next page`, the PR stays queued. The next scheduled `run` retries the read.

Prepared publications in SQLite contain the review text, inline findings, and proposed replies until delivery completes.
Existing pending signature deliveries are retried separately. `signature_pending` returns exit code `1` until such
a delivery succeeds. An unavailable cost estimate is not automatically recalculated.

## Run in production on macOS

Keep `publish: false` while setting up a production schedule.

1. Save every repository and trusted pull request author in `~/.config/reviewctl/config.yaml`.
2. Run `reviewctl doctor` and resolve every failed prerequisite.
3. Run `reviewctl --json run` once. The first successful discovery records the open pull requests as a baseline and
   does not queue them.
4. Add any existing pull requests that still need review with `reviewctl review` or `reviewctl bulk-review`.
5. Change `publish` to `true`, run `reviewctl doctor` again, then run `reviewctl --json run` once manually.
6. Follow [Schedule with launchd](#schedule-with-launchd).

Later scheduled runs queue pull requests from trusted authors when they become ready, receive a new head, or become
eligible after a `trusted_authors` change.

## Check prerequisites

Run `doctor` after configuration changes and before enabling a schedule.

```shell
reviewctl doctor
```

It checks the configuration, authenticated GitHub access to every configured repository, Codex, locked APM skills,
SQLite state, and required local paths. GitHub authentication and each repository lookup have separate 10-second
timeouts. The checks run in sequence, so the complete GitHub check can take longer than 10 seconds.
Resolve every failed check before running reviews.

## Queue pull requests

`review` and `bulk-review` update only the local queue. They do not invoke Codex or publish a GitHub review.

```shell
reviewctl review https://github.com/<owner>/<repository>/pull/<number>
reviewctl bulk-review https://github.com/<owner>/<repository>/pull/<number> \
  https://github.com/<owner>/<repository>/pull/<number>
```

Duplicate pull requests report `already_queued` and remain safe no-ops. An invalid pull request URL returns exit code
`2`.

## Control reviews from GitHub

Post a command as a pull request comment or in a review discussion. ReviewCTL accepts commands from the same trusted
GitHub accounts it accepts as PR authors. It processes new comments once, on its next poll or at a review pass boundary.

- `/reviewctl pause` saves the active pass when it finishes and holds publication and later passes.
- `/reviewctl resume` enables automation and processes queued work once, using the latest head. A saved publication is
  checked against the current PR and discussions before delivery. With an empty queue, automation resumes without a review.
- `/reviewctl review` requests one round, including on an already reviewed commit. During a pause, it allows one round
  to finish and publish while leaving the PR paused afterward. Pending duplicate requests share that round.

To move a finding out of the PR, ask in its open ReviewCTL thread: "Please create a separate issue for this finding
and close the discussion." ReviewCTL interprets ordinary replies from trusted human accounts and asks for clarification
when the request is tentative. It posts the issue link before resolving the thread and excludes the finding from
later PR reviews. Interpretation works while paused and does not start a code review.
See [transfer requests and recovery](../README.md#move-a-finding-to-a-separate-issue).

A new text reply from the PR author in an open ReviewCTL thread requests a round, even if the head stays the same.
Replies containing a ReviewCTL command follow that command's behavior instead.
Transfer requests and replies requiring transfer clarification are handled separately from code review feedback.
The controller groups pending replies and pushes into one review. On the first poll after setup or upgrade, it records
the starting point for commands and replies. GitHub reactions have no effect.

## Inspect state

`status` prints the pending queue, recent review history, and whether a `run` process holds the lock. It returns the
20 most recent history entries unless you set a limit.

The state directory also holds the PR history at `reviews/github/<owner>/<repo>/<number>/rounds/`. Each pass directory
contains the reviewed SHA and prepared draft in `pass.json`, the skill report in `review.json`, any referenced evidence
under `evidence/`, and publication outcomes under `outcomes/` once delivery is attempted. A later pass receives the
previous report path and the PR history directory.

The SQLite finding registry records the status, verification history, linked discussion, and closure information for
each finding. The saved `review.json` files use the same IDs across passes.

```shell
reviewctl status
reviewctl status --limit 50
```

## Run one cycle

`run` polls configured repositories, updates the local queue, and processes one queue snapshot. It is the only command
that invokes Codex and may publish GitHub reviews when `publish: true`.

```shell
reviewctl run
```

Only one `run` process can execute at once. A concurrent call reports `already_running` and exits successfully. A
failed discovery or review attempt makes `run` exit with code `1`. Transient failures remain queued for a later run.
An untrusted, closed, or draft pull request leaves the queue and can return through discovery after its eligibility
changes. A push during review can extend the same round and cause `run` to report its result after several passes.

A review attempt can take several minutes, and `run` writes its result after the attempt finishes. Use
`reviewctl status` to check `run_active`; do not interrupt an active attempt or start a replacement process.

## Use JSON and exit codes

Place `--json` before the command when a script needs one result object on standard output.

```shell
reviewctl --json doctor
reviewctl --json status --limit 50
```

Exit code `0` means success or a safe no-op, such as `already_queued` or `already_running`. Exit code `1` means an
operational failure. Exit code `2` means invalid syntax or input. In JSON mode, both successful and failed results go
to standard output. In human mode, `doctor` and completed `run` commands report operational failures on standard
output. Errors that stop a command before it produces a result, such as invalid invocation or input and `run`
configuration, lock, or state setup errors, go to standard error.

## Schedule with launchd

On macOS, install a `launchd` job with a 10-minute interval:

```shell
(
  set -e
  installer=$(mktemp)
  trap 'rm -f "$installer"' EXIT
  curl -fsSL https://raw.githubusercontent.com/denifilatoff/reviewctl/main/scripts/install-launchd.sh -o "$installer"
  sh "$installer" 600
)
```

The interval is optional and defaults to 300 seconds. The installer finds `reviewctl`, `gh`, `codex`, `apm`, and optional
`ccusage` in the current `PATH`, preserves the configured XDG locations, runs `reviewctl doctor` in the scheduled
environment, validates
the generated plist, and loads the job. It writes the plist under `~/Library/LaunchAgents` and logs under
`~/Library/Logs`. If a plist already exists, the installer asks before replacing it.

Inspect the loaded job and its logs with:

```shell
launchctl print "gui/$(id -u)/com.denifilatoff.reviewctl"
tail -n 100 "$HOME/Library/Logs/reviewctl.out.log"
tail -n 100 "$HOME/Library/Logs/reviewctl.err.log"
```

`state = not running` is expected between intervals because `reviewctl run` exits after one cycle. Confirm that
`runs` is greater than zero, `last exit code` is `0`, the latest standard-output record has `"status":"success"`,
and the standard-error log is empty.

Remove the scheduled job without deleting the binary, configuration, or SQLite state:

```shell
label=com.denifilatoff.reviewctl
plist="$HOME/Library/LaunchAgents/$label.plist"
launchctl bootout "gui/$(id -u)/$label"
rm -f "$plist"
```
