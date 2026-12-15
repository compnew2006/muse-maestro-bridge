package files_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
)

func TestManifestChunkRoundTripAndHashIntegrity(t *testing.T) {
	data := bytes.Repeat([]byte("bridge-artifact-"), 5000) // > 2 chunks
	m, chunks, err := files.Split("art-1", "reports/q1 summary.md", 0, data)
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode != files.ModeTransfer || m.Size != int64(len(data)) || m.ChunkCount != len(chunks) || len(chunks) < 3 {
		t.Fatalf("manifest: %+v chunks=%d", m, len(chunks))
	}
	payload, err := files.MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := files.ValidatePayload(protocol.MessageFileManifest, payload); err != nil {
		t.Fatal(err)
	}
	// Out-of-order assembly works; tampered chunk fails its hash.
	byIndex := map[int]files.Chunk{}
	for i := len(chunks) - 1; i >= 0; i-- {
		cp, err := files.MarshalChunk(chunks[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := files.ValidatePayload(protocol.MessageFileChunk, cp); err != nil {
			t.Fatal(err)
		}
		parsed, err := files.ParseChunk(cp)
		if err != nil {
			t.Fatal(err)
		}
		byIndex[parsed.Index] = parsed
	}
	got, err := files.Assemble(m, byIndex)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("assemble: err=%v equal=%v", err, bytes.Equal(got, data))
	}
	tampered := byIndex[0]
	tampered.Data = append([]byte(nil), tampered.Data...)
	tampered.Data[0] ^= 0xff
	byIndex[0] = tampered
	if _, err := files.Assemble(m, byIndex); err == nil {
		t.Fatal("tampered chunk assembled")
	}
	delete(byIndex, 1)
	byIndex[0] = chunks[0]
	if _, err := files.Assemble(m, byIndex); err == nil {
		t.Fatal("missing chunk assembled")
	}
	// Whole-file hash mismatch is caught even with self-consistent chunks.
	m2 := m
	m2.SHA256 = strings.Repeat("0", 64)
	full := map[int]files.Chunk{}
	for _, c := range chunks {
		full[c.Index] = c
	}
	if _, err := files.Assemble(m2, full); err == nil {
		t.Fatal("whole-hash mismatch assembled")
	}
}

func TestOversizeTransferRejectedReferenceAllowed(t *testing.T) {
	big := make([]byte, files.MaxTransferBytes+1)
	if _, _, err := files.Split("art-big", "big.bin", 0, big); err == nil {
		t.Fatal("oversize transfer split")
	}
	ref, err := files.ReferenceManifest("art-big", "big.bin", 0, int64(len(big)),
		strings.Repeat("a", 64), "https://example.invalid/artifacts/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Mode != files.ModeReference || ref.ChunkCount != 0 {
		t.Fatalf("reference manifest: %+v", ref)
	}
	// Reference over the reference cap, with credentials, or with a
	// secret-bearing query is not accepted.
	for _, bad := range []struct {
		size int64
		loc  string
	}{
		{files.MaxReferenceBytes + 1, "https://example.invalid/x.bin"},
		{10, "https://user:pass@example.invalid/x.bin"},
		{10, "https://example.invalid/x.bin?token=abc"},
		{10, "https://example.invalid/x.bin?api_key=abc"},
		{10, "https://example.invalid/x.bin?apikey=abc"},
		{10, "https://example.invalid/x.bin?api-key=abc"},
		{10, "https://example.invalid/x.bin?auth=abc"},
		{10, "https://example.invalid/x.bin?authorization=abc"},
		{10, "https://example.invalid/x.bin?X-Amz-Credential=abc"},
		{10, "https://example.invalid/x.bin?X-Amz-Signature=abc"},
		{10, "https://example.invalid/x.bin#token=abc"},
		{10, "https://example.invalid/x.bin#access_token=abc"},
		{10, "https://example.invalid/x.bin#api_key=abc"},
		{10, "repo:user:pass@example.invalid/owner/repo@main:big.bin"},
		{10, "repo:owner/repo@main:big.bin?token=abc"},
		{10, "repo:owner/repo@main:big.bin?api_key=abc"},
		{10, "repo:owner/repo@main:big.bin#token=abc"},
		{10, "repo:https://user:pass@example.invalid/owner/repo@main:big.bin"},
		{10, "file:///etc/passwd"},
		{10, ""},
	} {
		if _, err := files.ReferenceManifest("art-x", "x.bin", 0, bad.size, strings.Repeat("b", 64), bad.loc); err == nil {
			t.Fatalf("bad reference accepted: %+v", bad)
		}
	}
	// Credential-free locators stay accepted: a clean repo:
	// locator and an https URL with benign query/fragment.
	for _, good := range []string{
		"repo:compnew2006/example@abc123:dir/big.bin",
		"https://example.invalid/x.bin?version=2#section",
	} {
		if _, err := files.ReferenceManifest("art-x", "x.bin", 0, 10, strings.Repeat("b", 64), good); err != nil {
			t.Fatalf("good reference rejected %q: %v", good, err)
		}
	}
	// A transfer manifest claiming oversize is invalid on the wire.
	m, _, err := files.Split("art-1", "a.txt", 0, []byte("hi"))
	if err != nil {
		t.Fatal(err)
	}
	m.Size = files.MaxTransferBytes + 1
	payload, _ := json.Marshal(m)
	if err := files.ValidatePayload(protocol.MessageFileManifest, payload); err == nil {
		t.Fatal("oversize manifest validated")
	}
}

func TestTraversalAndExcludedTypesRejected(t *testing.T) {
	for _, name := range []string{
		"../escape.txt", "a/../../escape.txt", "/abs.txt", `a\windows.txt`,
		"C:/windows.txt", "a//b.txt", "./a.txt", "a/./b.txt", "", "a/",
		"a\x00b.txt", ".env", "config/.env", "id_rsa", "keys/id_ed25519",
		"id_rsa.bak", "keys/id_rsa.bak", "id_ed25519.old", "id_ecdsa.txt",
		".envrc", "config/.envrc", ".env-backup", ".env.local",
		"credentials.txt", "credentials.yaml", "credentials.yml",
		"aws/credentials.txt", "credentials.json.bak", ".netrc.bak",
		"cert.pem", "private.key", "credentials.json", "my-secret.txt",
		"run.sh", "setup.exe", "lib.so", "app.msi", "x.txt.exe", "x.exe.txt",
		"script.ps1", "archive.jar", ".git/config", "a/.ssh/known_hosts",
	} {
		if err := files.ValidateName(name); err == nil {
			t.Fatalf("outside the agreed scope/traversal name accepted: %q", name)
		}
	}
	for _, name := range []string{"report.md", "a/b/c data.csv", "photo-1.png", "deck.final.pdf"} {
		if err := files.ValidateName(name); err != nil {
			t.Fatalf("good name rejected %q: %v", name, err)
		}
	}
	// Executable magic under an innocent name is not accepted by content.
	for _, magic := range [][]byte{
		{'M', 'Z', 0x90, 0x00}, {0x7f, 'E', 'L', 'F'}, []byte("#!/bin/sh\necho hi\n"),
		{0xfe, 0xed, 0xfa, 0xce}, {0xce, 0xfa, 0xed, 0xfe},
		{0xfe, 0xed, 0xfa, 0xcf}, {0xcf, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe}, {0xca, 0xfe, 0xba, 0xbf},
	} {
		if _, _, err := files.Split("art-m", "innocent.txt", 0, magic); err == nil {
			t.Fatalf("executable content accepted: %q", magic)
		}
	}
	root := t.TempDir()
	if _, err := files.SafeJoin(root, "../escape.txt"); err == nil {
		t.Fatal("SafeJoin escaped")
	}
	joined, err := files.SafeJoin(root, "a/b.txt")
	if err != nil || joined != filepath.Join(root, "a", "b.txt") {
		t.Fatalf("SafeJoin: %q err=%v", joined, err)
	}
	// A symlinked component inside the root must not redirect a write.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := files.WriteAssembled(root, "link/evil.txt", []byte("x")); err == nil {
		t.Fatal("write through symlink accepted")
	}
	if _, err := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(err) {
		t.Fatal("symlink write landed outside")
	}
	// Normal write is 0600 and keeps the existing file instead of overwriting different content.
	if err := files.WriteAssembled(root, "a/b.txt", []byte("one")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "a", "b.txt"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v err=%v", info.Mode(), err)
	}
	if err := files.WriteAssembled(root, "a/b.txt", []byte("one")); err != nil {
		t.Fatalf("identical rewrite not accepted: %v", err)
	}
	if err := files.WriteAssembled(root, "a/b.txt", []byte("two")); err == nil {
		t.Fatal("conflicting overwrite accepted")
	}
}

func TestStrictPayloadShapes(t *testing.T) {
	m, chunks, err := files.Split("art-1", "a.txt", 0, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := files.MarshalManifest(m)
	var asMap map[string]any
	if err := json.Unmarshal(payload, &asMap); err != nil {
		t.Fatal(err)
	}
	asMap["raw_secret"] = "x"
	bad, _ := json.Marshal(asMap)
	if err := files.ValidatePayload(protocol.MessageFileManifest, bad); err == nil {
		t.Fatal("unknown manifest field accepted")
	}
	chunkPayload, _ := files.MarshalChunk(chunks[0])
	if err := files.ValidatePayload(protocol.MessageFileChunk, append(chunkPayload, ' ', '{', '}')); err == nil {
		t.Fatal("trailing data accepted")
	}
	// Chunk claiming more than ChunkBytes is invalid.
	big := files.Chunk{ArtifactID: "art-1", Index: 0, Data: make([]byte, files.ChunkBytes+1)}
	big.SHA256 = files.HashBytes(big.Data)
	bp, _ := json.Marshal(big)
	if err := files.ValidatePayload(protocol.MessageFileChunk, bp); err == nil {
		t.Fatal("oversize chunk validated")
	}
	// Request shape.
	rp, err := files.MarshalRequest(files.Request{ArtifactID: "art-1", Version: 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := files.ValidatePayload(protocol.MessageFileRequest, rp); err != nil {
		t.Fatal(err)
	}
	if err := files.ValidatePayload(protocol.MessageFileRequest, []byte(`{"artifact_id":"../x","version":0}`)); err == nil {
		t.Fatal("traversal artifact id accepted")
	}
	// Non-file types are not this package's business.
	if err := files.ValidatePayload(protocol.MessageTaskResult, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}
