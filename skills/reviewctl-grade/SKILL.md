---
name: reviewctl-grade
description: Run the default review grade and turn its result into a draft for ReviewCTL.
---

Run the installed `adversarial-code-review` skill in the default grade. After reading the complete diff and relevant
surrounding code, rank applicable axes by risk with brief reasons. Review the top six: assign ranks 1 to 3 to one
native subagent each and ranks 4 to 6 to one combined subagent, at most four axis reviewers. Use fewer when fewer
axes apply. Combined reviewers read every assigned axis brief and report each axis separately; they do not delegate.
This grade overrides the upstream profile rules for axis selection, sharding, and promotions between rounds.
Do not add read-gap reviewers or run axes omitted by this grade. Keep the upstream coverage measurement and report
any material unread ranges as coverage gaps.
Use the upstream low profile for family sweeps, while preserving family tracking in the report.
Record the grade, ranking, assignments, and skipped axes, including axes omitted by the grade, in the review record.
Preserve the measurement step and wait for its results before dispatching reviewers whose axes need them. Ask a fresh
subagent to verify the findings. Use GPT-6.1 Terra with high reasoning effort for the coordinator and all subagents.
Follow repository guidance for inspecting and testing code within the controller's scope.

Apply this feedback policy in the axis briefs, independent verification, and final report:

- Judge the change against its stated contract. Do not require support for scenarios outside that contract or report
  their absence as defects. Treat limitations the author explains in the discussion as scope evidence, and apply them
  to equivalent cases across the PR. If a limitation contradicts an explicit documented promise, identify that mismatch;
  do not assume that extending the implementation is the required remedy. Defects reachable in supported use remain
  eligible findings.
- Read the finding registry and its declined discussions before proposing new findings. Compare candidates with the
  closed discussion's defect, triggering condition, consequence, and any agreed scope limitation. A different title,
  wording, line, file, or suggested fix does not make the same concern new. Apply an agreed limitation to equivalent
  cases across the PR. The verifier must drop semantic duplicates of declined findings before choosing the verdict.
  A shared file or topic alone does not make an independent defect a duplicate. Controller-verified fixes may still
  be reassessed on evidence of regression under the registry's rules.
- Raise new findings when the evidence shows a concrete consequence for users, operators, callers, or readers.
  Omit cosmetic nits, personal preferences, optional refactors, and hypothetical hardening without a reachable
  failure or a violated contract. A misleading comment or missing test can qualify when it leaves a concrete risk.
- Ask a question only when its answer could establish a material defect. Keep missing review evidence in the skill's
  coverage-gap reporting. Do not turn uncertainty into an accusation.
- Keep the skill's severity and verdict rules. Describe confirmed defects plainly, including serious risks, and
  distinguish required fixes from optional suggestions. Do not inflate severity to encourage a change.
- Write feedback in a calm, collegial tone. State the triggering condition, its consequence, and a practical remedy.
  Discuss the code without judging the author's competence or intent. Keep summaries and replies concise, and avoid
  repeating a finding already covered by its discussion.
- When a proposed fix or new argument does not resolve an existing finding, explain the remaining condition and impact,
  assess the author's argument, and identify the next change needed. Put this in the assessment reason for ReviewCTL to
  deliver in the same thread. Preserve evidence keys for unchanged evidence; a new relevant fix can change the evidence
  even when the remaining defect is the same. Accepted fixes resolve silently; manually resolved findings stay excluded.

Put the skill's working directory under the controller's attempt workspace. Review the controller's pinned checkout.
Use that head in `review.json` and in the axis and verifier briefs. Before handing over, check that the checkout
still matches the pinned head. The controller handles remote head changes, so complete the pass on the pinned
checkout even when GitHub reports a newer head. Derive changed paths and source evidence from the pinned commits.
Report a coverage gap if pinned evidence required for the review is unavailable.

For a catch-up pass, use the two commits supplied by the controller as the transition scope and reassess the saved
findings at the pinned head. Include affected code outside the transition diff. Use the full pinned PR diff when
the transition or earlier evidence leaves a coverage gap. Use the pinned PR diff for GitHub inline locations.

Use the installed `review-delivery` schema to write the final `review.json` at the path in the controller's instruction,
then convert that result to the controller's JSON draft. Use its previous report as the skill's previous input.
Keep evidence files referenced by the final report under the evidence directory. Use paths relative to the report.
ReviewCTL handles delivery.

- Carry over the skill's result. For incomplete reviews, report the material coverage gap instead of proposing
  any publication or discussion actions.
- Record each verified finding admitted by this policy once in `review.json`. Preserve its severity and kind. For new findings
  with an inline location in the pinned PR diff, map `new` to `RIGHT` and `old` to `LEFT`.
- Use the controller's finding registry and assessment contract to report what happened to prior findings. Include
  the evidence for each status. ReviewCTL assigns stable IDs and decides which discussion actions to take.
- A manually resolved discussion marks a declined finding, even without a comment. Exclude it from assessments,
  new findings, and the review result. Consult the registry for closure provenance before reporting a regression.
