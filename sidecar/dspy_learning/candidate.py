"""Candidate template artifacts and the return path.

A compiled candidate is written as a reviewable artifact directory:
``template.txt`` + ``manifest.json`` (provenance, sample size, metrics,
budget ledger, SHA-256). The sidecar NEVER edits the live skill,
prompts, or any member-facing file in place — writing into those trees
is refused here, in code.

Return path (documented in ../README.md): human review of the manifest
and template -> approval -> the template ships inside a signed update
(internal/update: Ed25519-signed manifest, pinned update key, members
refuse unsigned/tampered/downgrading updates). No silent template
change ever reaches a member.
"""

from __future__ import annotations

import hashlib
import json
import os
from datetime import datetime, timezone

# Trees a candidate must never be written into directly.
_FORBIDDEN_PARTS = {"skill", "prompts"}


def write_candidate(
    out_dir: str,
    template_text: str,
    manifest: dict,
) -> dict:
    parts = set(os.path.normpath(os.path.abspath(out_dir)).split(os.sep))
    if parts & _FORBIDDEN_PARTS:
        raise ValueError(
            f"refusing to write candidate into {out_dir!r}: candidates return "
            "via review + signed update, never by editing skill/prompts in place"
        )
    os.makedirs(out_dir, exist_ok=True)
    template_path = os.path.join(out_dir, "template.txt")
    with open(template_path, "w", encoding="utf-8") as fh:
        fh.write(template_text)

    full = {
        **manifest,
        "status": "candidate-awaiting-review",
        "return_path": "human review -> signed update (internal/update); "
        "never a silent in-place edit",
        "created_at": datetime.now(timezone.utc).isoformat(),
        "template_sha256": hashlib.sha256(template_text.encode()).hexdigest(),
    }
    manifest_path = os.path.join(out_dir, "manifest.json")
    with open(manifest_path, "w", encoding="utf-8") as fh:
        json.dump(full, fh, indent=2, sort_keys=True)
        fh.write("\n")
    return {"template_path": template_path, "manifest_path": manifest_path, **full}
