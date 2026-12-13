package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/files"
	"muse-maestro-bridge/internal/protocol"
)

// fileEnvelope seals a file payload from a member to the maestro
// the way the client does, for the accept gate.
func fileEnvelope(t *testing.T, from *protocol.Identity, maestro *protocol.Identity,
	typ protocol.MessageType, id string, payload []byte) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: id, From: from.Member(), To: maestro.Member(),
		Type: typ, Scope: protocol.ScopePairwise, Payload: payload, SentAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(from, maestro.Public()); err != nil {
		t.Fatal(err)
	}
	return env
}

func acceptFile(t *testing.T, st *Store, env protocol.Envelope, event *FileEvent) AcceptResult {
	t.Helper()
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
		AcceptOptions{FileEvent: event}, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func uploadArtifact(t *testing.T, st *Store, from, maestro *protocol.Identity,
	artifactID, name string, base int, data []byte, idPrefix string) FileOutcome {
	t.Helper()
	m, chunks, err := files.Split(artifactID, name, base, data)
	if err != nil {
		t.Fatal(err)
	}
	mp, _ := files.MarshalManifest(m)
	res := acceptFile(t, st, fileEnvelope(t, from, maestro, protocol.MessageFileManifest, idPrefix+"-manifest", mp),
		&FileEvent{Manifest: &m})
	if res.FileOutcome == nil {
		t.Fatal("manifest produced no file outcome")
	}
	outcome := *res.FileOutcome
	for _, chunk := range chunks {
		c := chunk
		c.Version = outcome.Version
		cp, _ := files.MarshalChunk(c)
		res = acceptFile(t, st, fileEnvelope(t, from, maestro, protocol.MessageFileChunk,
			idPrefix+"-chunk-"+string(rune('a'+c.Index)), cp), &FileEvent{Chunk: &c})
		if res.FileOutcome != nil {
			outcome = *res.FileOutcome
		}
	}
	return outcome
}

func TestArtifactVersionsConflictAndCanonical(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)

	v1 := uploadArtifact(t, st, worker, maestro, "art-report", "report.md", 0, []byte("version one"), "u1")
	if v1.Version != 1 || v1.State != ArtifactComplete {
		t.Fatalf("v1 outcome: %+v", v1)
	}
	// Complete is not canonical: only an explicit accept moves the
	// canonical pointer.
	art, found, err := st.GetArtifact("art-report")
	if err != nil || !found || art.CanonicalVersion != 0 || len(art.Versions) != 1 {
		t.Fatalf("artifact before accept: %+v found=%v err=%v", art, found, err)
	}
	if _, _, err := st.CanonicalArtifact("art-report"); !errors.Is(err, ErrNoCanonicalVersion) {
		t.Fatalf("canonical before accept: %v", err)
	}
	if err := st.AcceptArtifactVersion("art-report", 1, "maestro", "reviewed", t0); err != nil {
		t.Fatal(err)
	}
	version, content, err := st.CanonicalArtifact("art-report")
	if err != nil || version.Version != 1 || string(content) != "version one" {
		t.Fatalf("canonical: %+v %q err=%v", version, content, err)
	}

	// Two members edit from canonical v1. The first completes as
	// the pending v2; the second, based on the same stale base,
	// lands as a visible conflict — canonical untouched.
	v2 := uploadArtifact(t, st, worker, maestro, "art-report", "report.md", 1, []byte("worker edit"), "u2")
	if v2.Version != 2 || v2.State != ArtifactComplete {
		t.Fatalf("v2 outcome: %+v", v2)
	}
	v3 := uploadArtifact(t, st, reviewer, maestro, "art-report", "report.md", 1, []byte("reviewer edit"), "u3")
	if v3.Version != 3 || v3.State != ArtifactConflict {
		t.Fatalf("v3 outcome: %+v", v3)
	}
	version, content, err = st.CanonicalArtifact("art-report")
	if err != nil || version.Version != 1 || string(content) != "version one" {
		t.Fatalf("canonical after conflict: %+v %q err=%v", version, content, err)
	}
	// History keeps every version with submitter and hash.
	art, _, err = st.GetArtifact("art-report")
	if err != nil || len(art.Versions) != 3 {
		t.Fatalf("history: %+v err=%v", art, err)
	}
	if art.Versions[2].SubmittedBy != "reviewer-a" || art.Versions[2].State != ArtifactConflict ||
		art.Versions[2].SHA256 != files.HashBytes([]byte("reviewer edit")) {
		t.Fatalf("conflict version record: %+v", art.Versions[2])
	}
	// Accepting the pending v2 moves canonical; the conflict v3
	// can then only be accepted explicitly as a resolution, or
	// rejected. Reject keeps canonical at v2.
	if err := st.AcceptArtifactVersion("art-report", 2, "maestro", "wins", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.RejectArtifactVersion("art-report", 3, "maestro", "superseded", t0); err != nil {
		t.Fatal(err)
	}
	version, content, err = st.CanonicalArtifact("art-report")
	if err != nil || version.Version != 2 || string(content) != "worker edit" {
		t.Fatalf("canonical v2: %+v %q err=%v", version, content, err)
	}
	// A canonical version cannot be rejected or re-accepted.
	if err := st.RejectArtifactVersion("art-report", 2, "maestro", "no", t0); err == nil {
		t.Fatal("canonical version rejected")
	}
	if err := st.AcceptArtifactVersion("art-report", 2, "maestro", "again", t0); err == nil {
		t.Fatal("canonical version re-accepted")
	}
}

func TestArtifactChunkIntegrityAndReference(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	data := bytes.Repeat([]byte("chunky-"), 9000)
	m, chunks, err := files.Split("art-data", "data.csv", 0, data)
	if err != nil {
		t.Fatal(err)
	}
	mp, _ := files.MarshalManifest(m)
	res := acceptFile(t, st, fileEnvelope(t, worker, maestro, protocol.MessageFileManifest, "c-manifest", mp),
		&FileEvent{Manifest: &m})
	version := res.FileOutcome.Version
	// A chunk for an unknown version is refused; a duplicate chunk
	// with different bytes is a conflict, never an overwrite.
	bad := chunks[0]
	bad.Version = 99
	bp, _ := files.MarshalChunk(bad)
	env := fileEnvelope(t, worker, maestro, protocol.MessageFileChunk, "c-bad", bp)
	wire, _ := protocol.Encode(env)
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
		AcceptOptions{FileEvent: &FileEvent{Chunk: &bad}}, t0); err == nil {
		t.Fatal("chunk for unknown version accepted")
	}
	for _, chunk := range chunks {
		c := chunk
		c.Version = version
		cp, _ := files.MarshalChunk(c)
		acceptFile(t, st, fileEnvelope(t, worker, maestro, protocol.MessageFileChunk,
			"c-chunk-"+string(rune('a'+c.Index)), cp), &FileEvent{Chunk: &c})
	}
	art, _, err := st.GetArtifact("art-data")
	if err != nil || art.Versions[0].State != ArtifactComplete {
		t.Fatalf("assembled artifact: %+v err=%v", art, err)
	}
	// Whole-hash mismatch: manifest declares another file's hash,
	// chunks are self-consistent — completion must fail visibly.
	m2, chunks2, err := files.Split("art-lie", "lie.txt", 0, []byte("real bytes"))
	if err != nil {
		t.Fatal(err)
	}
	m2.SHA256 = files.HashBytes([]byte("other bytes"))
	mp2, _ := files.MarshalManifest(m2)
	res = acceptFile(t, st, fileEnvelope(t, worker, maestro, protocol.MessageFileManifest, "l-manifest", mp2),
		&FileEvent{Manifest: &m2})
	c := chunks2[0]
	c.Version = res.FileOutcome.Version
	cp, _ := files.MarshalChunk(c)
	env = fileEnvelope(t, worker, maestro, protocol.MessageFileChunk, "l-chunk", cp)
	wire, _ = protocol.Encode(env)
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
		AcceptOptions{FileEvent: &FileEvent{Chunk: &c}}, t0); err == nil {
		t.Fatal("hash-lying artifact completed")
	}
	art, _, err = st.GetArtifact("art-lie")
	if err != nil || art.Versions[0].State == ArtifactComplete {
		t.Fatalf("lying artifact state: %+v err=%v", art, err)
	}

	// Reference mode: no bytes, canonical accept works, content
	// fetch reports the reference instead of bytes.
	ref, err := files.ReferenceManifest("art-big", "big.bin", 0, 50<<20,
		strings.Repeat("c", 64), "repo:compnew2006/example@abc123:big.bin")
	if err != nil {
		t.Fatal(err)
	}
	rp, _ := files.MarshalManifest(ref)
	res = acceptFile(t, st, fileEnvelope(t, worker, maestro, protocol.MessageFileManifest, "r-manifest", rp),
		&FileEvent{Manifest: &ref})
	if res.FileOutcome.State != ArtifactReference {
		t.Fatalf("reference outcome: %+v", res.FileOutcome)
	}
	if err := st.AcceptArtifactVersion("art-big", res.FileOutcome.Version, "owner", "ok", t0); err != nil {
		t.Fatal(err)
	}
	versionRec, content, err := st.CanonicalArtifact("art-big")
	if err != nil || content != nil || versionRec.Reference == "" {
		t.Fatalf("canonical reference: %+v content=%v err=%v", versionRec, content, err)
	}
	// Name change under an existing artifact id is refused.
	rename, _, err := files.Split("art-big", "renamed.bin", 1, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	rnp, _ := files.MarshalManifest(rename)
	env = fileEnvelope(t, worker, maestro, protocol.MessageFileManifest, "r-rename", rnp)
	wire, _ = protocol.Encode(env)
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
		AcceptOptions{FileEvent: &FileEvent{Manifest: &rename}}, t0); err == nil {
		t.Fatal("artifact rename accepted")
	}
}
