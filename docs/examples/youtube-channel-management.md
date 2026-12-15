# Example tasks — YouTube channel management

Sensitivity note for both examples: uploading, scheduling, publishing,
deleting, or changing settings on the owner's channel, replying to comments
in the owner's name, and any monetization/payment action are sensitive
actions (skill section 6) and wait for recorded owner approval — unless the
owner has given a standing, recorded publishing authorization for this
channel and this content type, in which case work inside that authorization
and note to the maestro anything outside it. Channel credentials and API keys never
travel over the bridge. Every factual/medical/financial claim in a video is
checked against a trusted source named in the result; unclear rights or an
unverifiable claim stops the task, it is never published as-is.

## 1. A week of scheduled Shorts, prepared for approval (large)

```text
Title: Prepare {{N}} Shorts for {{CHANNEL}} — week of {{DATE}}
Goal: {{N}} finished vertical Shorts (about 30 seconds each) with titles,
  descriptions, tags, and a proposed schedule, ready for owner approval
  or covered by the owner's standing publishing authorization for this
  channel.
Scope of work:
  - Topics from {{TOPIC_SOURCE}}; evergreen unless the brief says news.
  - Each video: verified facts with the trusted source named, clear
    on-screen text, {{VOICEOVER_RULE}}, no progress bar.
  - Multilingual where the channel requires it: {{AUDIO_TRACKS_AND_SRT}}
    (e.g. AR + ES audio, EN/AR/ES subtitles), checked on the rendered file.
  - Proposed publish times: {{CADENCE}} in {{TIMEZONE}}; do not change
    channel settings, playlists, or community posts in this task.
Deliverable: the video files (references + SHA-256), a table of
  title/description/tags/scheduled time per video, sources per claim, and
  open risks.
Sensitivity: large (two reviewers). Side-effect class: repeatable for
  preparation; uploading/scheduling is never-auto-retry and, without a
  standing recorded authorization, waits at the owner gate — an unresolved
  upload outcome is never retried blindly.
Review: two reviewers; one checks claims/sources, one checks render,
  subtitles/audio, and metadata.
```

## 2. Channel audit with a repair list (normal)

```text
Title: Audit {{CHANNEL}} — last {{PERIOD}}
Goal: A ranked repair list the owner can approve item by item, grounded in
  the channel's own numbers, not generic advice.
Scope of work:
  - Read-only: analytics, titles/thumbnails, retention, traffic sources,
    subtitle/audio coverage, scheduled queue health.
  - Name the evidence per finding (video, metric, date range).
  - Separate: fix now (broken/missing), test next (title/thumbnail/topic),
    leave alone (working; say why).
  - No uploads, edits, deletions, comment replies, or settings changes in
    this task.
Deliverable: the audit report with the ranked list, expected effect and
  effort per item, and open risks.
Sensitivity: normal. Side-effect class: repeatable. Executing any repair
  that publishes, deletes, or changes settings is a separate sensitive
  task at the owner gate.
Review: one reviewer checks that every finding cites channel evidence.
```
