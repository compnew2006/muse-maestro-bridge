# Example tasks — software development

Sensitivity note for all three examples: merging to a protected branch,
deploying, changing production configuration, granting repository access,
and deleting anything irreversible are sensitive actions (skill section 6)
and wait for recorded owner approval. A tested branch/PR and evidence are
the deliverable until that approval exists. No credentials, tokens, or
`.env` content ever travel in the task, files, or result.

## 1. Fix a reported bug (normal)

```text
Title: Fix {{BUG_SUMMARY}} in {{REPO}}
Goal: The reported failure no longer reproduces, proven by a regression
  test that fails before the fix and passes after it.
Scope of work:
  - Reproduce first from the report: {{REPRO_STEPS_OR_ISSUE_LINK}}.
  - Find the root cause in code; do not patch the symptom only.
  - Smallest fix that removes the cause; no unrelated refactoring.
  - Add/extend a regression test covering the reported case.
  - Run the full test suite and the linter/vet for the touched module.
  - Out of scope: dependency upgrades, schema migrations, deploys.
Deliverable: a branch/PR link (or patch file via the bridge file system),
  the regression test name, before/after test output, and open risks.
Sensitivity: normal. Side-effect class: repeatable.
Review: one reviewer; accept only with the regression test green.
```

## 2. Add a feature behind tests (large)

```text
Title: Add {{FEATURE}} to {{REPO}}
Goal: {{USER_VISIBLE_OUTCOME}}, working end to end behind
  {{FEATURE_FLAG_OR_CONFIG}} if one exists, with existing behavior unchanged
  when it is off.
Scope of work:
  - Read the existing module first; follow its patterns and naming.
  - Write the failing tests for the new behavior before the implementation.
  - Implement the minimum that passes; keep the public API backward
    compatible unless the brief says otherwise.
  - Update the README/docs section that describes this area.
  - Run the full suite; report anything that was already failing before
    your change, separately from your results.
  - Out of scope: merging, releasing, production configuration, new paid
    services or dependencies with a non-permissive license (flag AGPL).
Deliverable: branch/PR link, test list with results, a short design note
  (what changed, what did not, migration/rollback note), open risks.
Sensitivity: large (two reviewers). Side-effect class: repeatable.
  Merging/deploying afterwards is a separate sensitive task at the owner
  gate, not part of this brief.
```

## 3. Independent pull-request review (normal)

```text
Title: Review PR {{PR_LINK}} in {{REPO}}
Goal: A verdict the owner can act on without re-reading the whole diff:
  accept / repair / reject, with findings tied to file and line.
Scope of work:
  - Check correctness against the PR's stated goal, not style preference.
  - Check tests actually cover the changed behavior; run them if feasible.
  - Flag security issues explicitly: secrets in code/history, authz gaps,
    input handling, unsafe deserialization, credential-bearing URLs.
  - Flag license problems in any new dependency (MIT preferred, AGPL
    flagged).
  - Do not push commits to the PR branch; review only.
Deliverable: verdict with reason, findings list (blocking vs non-blocking),
  evidence (test output or the exact lines), open risks.
Sensitivity: normal. Side-effect class: repeatable. Posting the review
  publicly in the owner's name is external publishing — prepare the text;
  sending it waits for owner approval unless the owner already approved
  posting reviews in this repository.
```
