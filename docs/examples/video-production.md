# Example tasks — video production

Sensitivity note for both examples: publishing/uploading a video in the
owner's name, buying stock/music/licenses, and using a person's likeness or
voice are sensitive actions (skill section 6) and wait for recorded owner
approval. The finished file plus the exact title/description/tags prepared
for approval are the deliverable until that approval exists. Music and
assets must be rights-cleared for the channel; if rights are unclear, stop
and note to the maestro instead of substituting an unknown-source asset.

## 1. Short technical news video (normal)

```text
Title: 10-second technical news video — {{NEWS_ITEM}}
Goal: One vertical video (9:16, about 10 seconds) that carries the whole
  news item as on-screen text with background music only: no people, no
  voiceover, technical style.
Scope of work:
  - Verify the item against a trusted source first; name the source and
    date in your result. If the item does not verify, stop and report —
    do not produce the video.
  - On-screen text: headline, the 2–3 facts that matter, source line.
    Readable at phone size; no progress bar.
  - Motion throughout (kinetic type / pan / zoom), never a static card.
  - Background music only, rights-cleared, ducked under nothing (no voice).
  - Export {{RESOLUTION}} MP4 plus a poster frame.
Deliverable: the video file (bridge file transfer or reference + SHA-256),
  the exact on-screen text, the source used, and open risks.
Sensitivity: normal. Side-effect class: repeatable. Publishing it is a
  separate sensitive step at the owner gate.
Review: one reviewer checks facts against the cited source and text
  legibility before acceptance.
```

## 2. Product video from photos (normal)

```text
Title: Product video — {{PRODUCT_NAME}}
Goal: A 15–20 second vertical product video from the supplied photos, with
  motion throughout, ready for the owner's shop/channel.
Scope of work:
  - Use only the photos supplied in this task: {{PHOTO_REFERENCES}}.
  - Crop and colour/clarity-enhance each photo before animating; never
    invent product features, prices, or claims that are not in the brief.
  - On-screen text: product name, {{KEY_SELLING_POINTS}}, and
    {{PRICE_OR_OFFER}} only if the owner supplied it in this brief.
  - Background music only, rights-cleared; no voiceover unless the brief
    explicitly asks for one.
  - Export {{RESOLUTION}} MP4 plus a poster frame.
Deliverable: the video file (bridge file transfer or reference + SHA-256),
  the exact on-screen text, and open risks (e.g. a photo too low-resolution
  to use).
Sensitivity: normal. Side-effect class: repeatable. Posting it to a shop
  or social account in the owner's name waits for owner approval; a price
  or offer claim the owner did not supply is never added.
Review: one reviewer checks claims against the brief and photo quality.
```
