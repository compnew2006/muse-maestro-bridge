// Package files is artifact transfer through the bridge (Task 10):
// the strict payload shapes for file.manifest / file.chunk /
// file.request, chunking and hash-verified assembly, and the safe
// local write that lands a received artifact under a member's files
// root without ever escaping it.
//
// Decisions delegated by the owner for this task (recorded in
// HANDOFF.md and the skill):
//
//   - Transfer vs reference: hybrid. Artifacts up to
//     MaxTransferBytes travel through the bridge as sealed chunks;
//     larger artifacts travel as a reference manifest only (name,
//     size, SHA-256, and a credential-free locator) and the bytes
//     move over the owner's own channel (git, drive), verified
//     against the manifest hash on arrival. Secrets never travel
//     either way (skill §9).
//   - Canonical home: the maestro. Members upload versions to the
//     maestro, which holds every version and the canonical
//     (accepted) pointer; distribution is maestro → member on
//     request. Peer-to-peer file bytes use the recorded path rather than go around the record.
//   - A version becomes canonical only by an explicit accept at
//     the maestro; a submission based on a stale base is kept as a
//     visible conflict version, never a silent overwrite.
package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"

	"wakilmesh/internal/protocol"
)

// ErrInvalidPayload marks a file payload that fails the strict
// shape, size, name, or hash rules: answered with a clear note at whichever
// end can read it, never assembled, never written.
var ErrInvalidPayload = errors.New("files: invalid payload")

// ErrConflict marks a local write that would overwrite different
// content: the existing file wins and the conflict surfaces.
var ErrConflict = errors.New("files: conflicting content already present")

const (
	// MaxTransferBytes caps bytes that travel through the bridge.
	// At ChunkBytes per sealed envelope that is 64 envelopes worst
	// case — a deliverable, not a bulk channel. Larger artifacts
	// use reference mode.
	MaxTransferBytes = 2 << 20
	// MaxReferenceBytes caps the declared size of a reference-mode
	// artifact (metadata only travels; the cap keeps a manifest
	// from declaring absurdities).
	MaxReferenceBytes = 1 << 30
	// ChunkBytes is the plaintext per file.chunk envelope. Sealed
	// and base64-encoded it stays well inside the mailbox relay's
	// 65536-byte body cap.
	ChunkBytes = 32 << 10
	// MaxChunks follows from the two caps above.
	MaxChunks = MaxTransferBytes / ChunkBytes

	maxNameBytes    = 512
	maxArtifactID   = 128
	maxReferenceLen = 1024
	maxSegmentBytes = 255
)

// Mode is how an artifact version travels.
type Mode string

const (
	ModeTransfer  Mode = "transfer"
	ModeReference Mode = "reference"
)

func (m Mode) Valid() bool { return m == ModeTransfer || m == ModeReference }

// Manifest declares one artifact version. On upload Version is 0
// (the maestro allocates it) and BaseVersion is the canonical
// version the submitter based the edit on (0 for a new artifact).
// On distribution the maestro sets Version to the version being
// sent. Reference is set only in reference mode.
type Manifest struct {
	ArtifactID  string `json:"artifact_id"`
	Name        string `json:"name"`
	Mode        Mode   `json:"mode"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ChunkCount  int    `json:"chunk_count"`
	ChunkSize   int    `json:"chunk_size"`
	BaseVersion int    `json:"base_version"`
	Version     int    `json:"version,omitempty"`
	Reference   string `json:"reference,omitempty"`
}

// Chunk carries one slice of a transfer-mode artifact. Data is
// base64 on the wire (encoding/json []byte); SHA256 is the hex
// hash of Data alone, so a bad chunk is caught before assembly.
type Chunk struct {
	ArtifactID string `json:"artifact_id"`
	Version    int    `json:"version,omitempty"`
	Index      int    `json:"index"`
	SHA256     string `json:"sha256"`
	Data       []byte `json:"data"`
}

// Request asks the maestro for an artifact version; Version 0
// means the canonical accepted version.
type Request struct {
	ArtifactID string `json:"artifact_id"`
	Version    int    `json:"version"`
}

// HashBytes is the hex SHA-256 used across manifests and chunks.
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validArtifactID(id string) bool {
	if id == "" || len(id) > maxArtifactID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return !strings.Contains(id, "..")
}

// excludedExts never travel through the bridge, in any path
// segment's extension: executables, installers, scripts, and
// credential material. An artifact that must move as one of these
// moves over the owner's own channel, by owner decision, not here.
var excludedExts = map[string]bool{
	".exe": true, ".dll": true, ".so": true, ".dylib": true,
	".msi": true, ".dmg": true, ".pkg": true, ".deb": true,
	".rpm": true, ".com": true, ".scr": true, ".bat": true,
	".cmd": true, ".ps1": true, ".sh": true, ".bash": true,
	".zsh": true, ".jar": true, ".class": true, ".appimage": true,
	".pem": true, ".key": true, ".p12": true, ".pfx": true,
	".keystore": true, ".kdbx": true,
}

// excludedBaseNames are credential files by name, any directory.
var excludedBaseNames = map[string]bool{
	".env": true, ".envrc": true, "id_rsa": true, "id_ed25519": true,
	"id_ecdsa": true, "id_dsa": true, ".netrc": true,
	"credentials": true, "credentials.json": true,
}

// credentialStems are credential files by stem: a copy or rename
// (id_rsa.bak, credentials.txt, credentials.yaml, .netrc.old) is
// the same material under a new suffix, so any separator suffix
// after the stem is not accepted too. The one exception is an SSH
// public key (id_rsa.pub), which is not secret.
var credentialStems = []string{
	"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "credentials", ".netrc",
}

func isCredentialName(lower string) bool {
	if excludedBaseNames[lower] {
		return true
	}
	// .env variants: .env.local, .env-backup, .envrc.bak, …
	for _, prefix := range []string{".env.", ".env-", ".env_", ".envrc.", ".envrc-", ".envrc_"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, stem := range credentialStems {
		if !strings.HasPrefix(lower, stem) || len(lower) == len(stem) {
			continue
		}
		rest := lower[len(stem):]
		if rest == ".pub" && strings.HasPrefix(stem, "id_") {
			return false
		}
		if rest[0] == '.' || rest[0] == '-' || rest[0] == '_' {
			return true
		}
	}
	return false
}

// ValidateName checks an artifact's relative path: slash-separated,
// no traversal, no absolute or drive forms, no backslash, no
// control characters, no hidden credential directories, and no
// outside the agreed scope type in any segment. The name is a label inside the
// artifact store, never a path the sender chooses on the
// recipient's disk beyond the files root (see SafeJoin).
func ValidateName(name string) error {
	if name == "" || len(name) > maxNameBytes {
		return fmt.Errorf("%w: name length %d out of bounds", ErrInvalidPayload, len(name))
	}
	if strings.ContainsRune(name, '\\') || strings.ContainsRune(name, 0) {
		return fmt.Errorf("%w: name %q carries backslash or NUL", ErrInvalidPayload, name)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: name %q carries control characters", ErrInvalidPayload, name)
		}
	}
	if path.IsAbs(name) || (len(name) >= 2 && name[1] == ':') {
		return fmt.Errorf("%w: name %q is absolute", ErrInvalidPayload, name)
	}
	if path.Clean(name) != name {
		return fmt.Errorf("%w: name %q is not a clean relative path", ErrInvalidPayload, name)
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." || len(segment) > maxSegmentBytes {
			return fmt.Errorf("%w: name %q has a bad segment", ErrInvalidPayload, name)
		}
		lower := strings.ToLower(segment)
		if lower == ".git" || lower == ".ssh" || lower == ".gnupg" || lower == ".aws" {
			return fmt.Errorf("%w: name %q enters a credential directory", ErrInvalidPayload, name)
		}
		if isCredentialName(lower) {
			return fmt.Errorf("%w: name %q is credential material", ErrInvalidPayload, name)
		}
		if strings.Contains(lower, "secret") {
			return fmt.Errorf("%w: name %q declares itself secret material", ErrInvalidPayload, name)
		}
		// Every dotted suffix is checked, so x.exe.txt and
		// x.txt.exe are both not accepted.
		for rest := lower; ; {
			i := strings.Index(rest, ".")
			if i < 0 {
				break
			}
			rest = rest[i:]
			if ext := rest; excludedExts[ext] {
				return fmt.Errorf("%w: name %q has an excluded type %s", ErrInvalidPayload, name, ext)
			}
			// Also check the first extension alone: x.exe.txt.
			if j := strings.Index(rest[1:], "."); j >= 0 && excludedExts[rest[:j+1]] {
				return fmt.Errorf("%w: name %q has an excluded type %s", ErrInvalidPayload, name, rest[:j+1])
			}
			rest = rest[1:]
		}
	}
	return nil
}

// machOMagics are every Mach-O header form: 32/64-bit in both
// byte orders, plus fat (universal) binaries in both orders.
var machOMagics = [][]byte{
	{0xfe, 0xed, 0xfa, 0xce}, {0xce, 0xfa, 0xed, 0xfe},
	{0xfe, 0xed, 0xfa, 0xcf}, {0xcf, 0xfa, 0xed, 0xfe},
	{0xca, 0xfe, 0xba, 0xbe}, {0xbe, 0xba, 0xfe, 0xca},
	{0xca, 0xfe, 0xba, 0xbf}, {0xbf, 0xba, 0xfe, 0xca},
}

// validateContent does not accept executable magic under an innocent name:
// MZ (Windows), ELF, Mach-O, and shebang scripts. The bridge
// carries deliverables, not programs to run.
func validateContent(data []byte) error {
	switch {
	case len(data) >= 2 && data[0] == 'M' && data[1] == 'Z':
		return fmt.Errorf("%w: content is a Windows executable", ErrInvalidPayload)
	case len(data) >= 4 && data[0] == 0x7f && string(data[1:4]) == "ELF":
		return fmt.Errorf("%w: content is an ELF executable", ErrInvalidPayload)
	case bytes.HasPrefix(data, []byte("#!")):
		return fmt.Errorf("%w: content is a script", ErrInvalidPayload)
	}
	if len(data) >= 4 {
		for _, magic := range machOMagics {
			if bytes.Equal(data[:4], magic) {
				return fmt.Errorf("%w: content is a Mach-O executable", ErrInvalidPayload)
			}
		}
	}
	return nil
}

// credentialParamKey reports whether a query/fragment parameter
// name names credential material: token/secret/password/signature/
// credential/api-key/auth families, in any separator or case form
// (api_key, apikey, api-key, X-Amz-Credential, auth, …). Matching
// is on the separator-stripped name for the strong families and
// on whole components for short names, so a benign ?author= stays
// allowed while ?auth= is not accepted.
func credentialParamKey(key string) bool {
	lower := strings.ToLower(key)
	norm := strings.NewReplacer("-", "", "_", "", ".", "").Replace(lower)
	for _, frag := range []string{
		"token", "secret", "password", "passwd", "signature",
		"credential", "apikey", "privatekey", "accesskey",
		"authorization", "sessionkey", "authkey",
	} {
		if strings.Contains(norm, frag) {
			return true
		}
	}
	for _, component := range strings.FieldsFunc(lower, func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	}) {
		switch component {
		case "auth", "sig", "key", "pwd", "authenticate", "authentication":
			return true
		}
	}
	return false
}

// paramsCarryCredential scans a parameter string (a URL fragment
// or a repo path) for key=value / key:value pairs whose key names
// credential material, and for user:pass@ forms. A fragment is
// not a safe hiding place: #token=… is not accepted like ?token=….
func paramsCarryCredential(s string) bool {
	if i := strings.Index(s, "@"); i > 0 && strings.Contains(s[:i], ":") {
		return true
	}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '&' || r == ';' || r == '/'
	}) {
		key := part
		if i := strings.IndexAny(key, "=:"); i >= 0 {
			key = key[:i]
		} else {
			continue
		}
		if i := strings.LastIndexAny(key, "?#"); i >= 0 {
			key = key[i+1:]
		}
		if credentialParamKey(key) {
			return true
		}
	}
	return false
}

func validRepoSegment(s string, allowSlash bool) bool {
	if s == "" || s == "." || s == ".." ||
		strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") ||
		strings.Contains(s, "//") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.':
		case c == '/' && allowSlash:
		default:
			return false
		}
	}
	return true
}

// validateRepoReference strictly parses
// repo:<owner>/<repo>@<rev>:<path>. The strict shape is the
// credential check: user:pass@host, a query/fragment tail, or an
// embedded URL cannot fit it, so none of them can smuggle a
// credential into the locator.
func validateRepoReference(locator string) error {
	rest := strings.TrimPrefix(locator, "repo:")
	if rest == "" || strings.Contains(rest, "..") || strings.ContainsAny(rest, "?#") {
		return fmt.Errorf("%w: bad repo reference", ErrInvalidPayload)
	}
	owner, rest, ok := strings.Cut(rest, "/")
	if !ok {
		return fmt.Errorf("%w: bad repo reference", ErrInvalidPayload)
	}
	repoName, rest, ok := strings.Cut(rest, "@")
	if !ok {
		return fmt.Errorf("%w: bad repo reference", ErrInvalidPayload)
	}
	rev, pathPart, ok := strings.Cut(rest, ":")
	if !ok || pathPart == "" || strings.HasPrefix(pathPart, "/") {
		return fmt.Errorf("%w: bad repo reference", ErrInvalidPayload)
	}
	if !validRepoSegment(owner, false) || !validRepoSegment(repoName, false) ||
		!validRepoSegment(rev, true) {
		return fmt.Errorf("%w: bad repo reference", ErrInvalidPayload)
	}
	if paramsCarryCredential(pathPart) {
		return fmt.Errorf("%w: repo reference carries a credential", ErrInvalidPayload)
	}
	return nil
}

func validateReference(locator string) error {
	if locator == "" || len(locator) > maxReferenceLen {
		return fmt.Errorf("%w: reference locator length out of bounds", ErrInvalidPayload)
	}
	for _, r := range locator {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: reference locator carries whitespace/control", ErrInvalidPayload)
		}
	}
	// repo:<owner>/<repo>@<rev>:<path> names a file in a repo the
	// owner controls, without embedding any credential.
	if strings.HasPrefix(locator, "repo:") {
		return validateRepoReference(locator)
	}
	u, err := url.Parse(locator)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%w: reference must be an https URL or repo: locator", ErrInvalidPayload)
	}
	if u.User != nil {
		return fmt.Errorf("%w: reference URL carries credentials", ErrInvalidPayload)
	}
	for key := range u.Query() {
		if credentialParamKey(key) {
			return fmt.Errorf("%w: reference URL carries a credential parameter", ErrInvalidPayload)
		}
	}
	if u.Fragment != "" && paramsCarryCredential(u.Fragment) {
		return fmt.Errorf("%w: reference URL fragment carries a credential", ErrInvalidPayload)
	}
	return nil
}

func validHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}

// Validate checks a manifest's shape and limits.
func (m Manifest) Validate() error {
	if !validArtifactID(m.ArtifactID) {
		return fmt.Errorf("%w: bad artifact_id %q", ErrInvalidPayload, m.ArtifactID)
	}
	if err := ValidateName(m.Name); err != nil {
		return err
	}
	if !m.Mode.Valid() {
		return fmt.Errorf("%w: unknown mode %q", ErrInvalidPayload, m.Mode)
	}
	if !validHash(m.SHA256) {
		return fmt.Errorf("%w: sha256 must be 64 lowercase hex", ErrInvalidPayload)
	}
	if m.BaseVersion < 0 || m.Version < 0 {
		return fmt.Errorf("%w: negative version", ErrInvalidPayload)
	}
	switch m.Mode {
	case ModeTransfer:
		if m.Reference != "" {
			return fmt.Errorf("%w: transfer manifest carries a reference", ErrInvalidPayload)
		}
		if m.Size < 0 || m.Size > MaxTransferBytes {
			return fmt.Errorf("%w: transfer size %d exceeds %d (use reference mode)", ErrInvalidPayload, m.Size, MaxTransferBytes)
		}
		if m.ChunkSize != ChunkBytes {
			return fmt.Errorf("%w: chunk_size %d, want %d", ErrInvalidPayload, m.ChunkSize, ChunkBytes)
		}
		want := int((m.Size + ChunkBytes - 1) / ChunkBytes)
		if m.Size == 0 {
			want = 0
		}
		if m.ChunkCount != want || m.ChunkCount > MaxChunks {
			return fmt.Errorf("%w: chunk_count %d does not match size %d", ErrInvalidPayload, m.ChunkCount, m.Size)
		}
	case ModeReference:
		if m.ChunkCount != 0 || m.ChunkSize != 0 {
			return fmt.Errorf("%w: reference manifest carries chunks", ErrInvalidPayload)
		}
		if m.Size < 0 || m.Size > MaxReferenceBytes {
			return fmt.Errorf("%w: reference size %d exceeds %d", ErrInvalidPayload, m.Size, MaxReferenceBytes)
		}
		if err := validateReference(m.Reference); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks a chunk's shape and its own hash.
func (c Chunk) Validate() error {
	if !validArtifactID(c.ArtifactID) {
		return fmt.Errorf("%w: bad artifact_id %q", ErrInvalidPayload, c.ArtifactID)
	}
	if c.Index < 0 || c.Index >= MaxChunks {
		return fmt.Errorf("%w: chunk index %d out of bounds", ErrInvalidPayload, c.Index)
	}
	if c.Version < 0 {
		return fmt.Errorf("%w: negative version", ErrInvalidPayload)
	}
	if len(c.Data) == 0 || len(c.Data) > ChunkBytes {
		return fmt.Errorf("%w: chunk data %d bytes out of bounds", ErrInvalidPayload, len(c.Data))
	}
	if !validHash(c.SHA256) || HashBytes(c.Data) != c.SHA256 {
		return fmt.Errorf("%w: chunk hash does not match its data", ErrInvalidPayload)
	}
	return nil
}

// Validate checks a request's shape.
func (r Request) Validate() error {
	if !validArtifactID(r.ArtifactID) {
		return fmt.Errorf("%w: bad artifact_id %q", ErrInvalidPayload, r.ArtifactID)
	}
	if r.Version < 0 {
		return fmt.Errorf("%w: negative version", ErrInvalidPayload)
	}
	return nil
}

// Split builds the transfer manifest and chunks for data, refusing
// oversize, outside the agreed scope names, and executable content before any
// envelope is sealed.
func Split(artifactID, name string, baseVersion int, data []byte) (Manifest, []Chunk, error) {
	if len(data) > MaxTransferBytes {
		return Manifest{}, nil, fmt.Errorf("%w: %d bytes exceeds transfer cap %d (use reference mode)",
			ErrInvalidPayload, len(data), MaxTransferBytes)
	}
	if err := validateContent(data); err != nil {
		return Manifest{}, nil, err
	}
	m := Manifest{
		ArtifactID: artifactID, Name: name, Mode: ModeTransfer,
		Size: int64(len(data)), SHA256: HashBytes(data),
		ChunkSize: ChunkBytes, BaseVersion: baseVersion,
	}
	var chunks []Chunk
	for offset := 0; offset < len(data); offset += ChunkBytes {
		end := min(offset+ChunkBytes, len(data))
		slice := append([]byte(nil), data[offset:end]...)
		chunks = append(chunks, Chunk{
			ArtifactID: artifactID, Index: len(chunks),
			SHA256: HashBytes(slice), Data: slice,
		})
	}
	m.ChunkCount = len(chunks)
	if err := m.Validate(); err != nil {
		return Manifest{}, nil, err
	}
	return m, chunks, nil
}

// ReferenceManifest builds a reference-mode manifest: metadata and
// hash travel, bytes do not.
func ReferenceManifest(artifactID, name string, baseVersion int, size int64, sha256Hex, locator string) (Manifest, error) {
	m := Manifest{
		ArtifactID: artifactID, Name: name, Mode: ModeReference,
		Size: size, SHA256: sha256Hex, BaseVersion: baseVersion,
		Reference: locator,
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Assemble verifies every chunk hash, the total size, the
// whole-file hash, and the content rules, then returns the bytes.
// Anything short of exact is an error; there is no partial file.
func Assemble(m Manifest, chunks map[int]Chunk) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if m.Mode != ModeTransfer {
		return nil, fmt.Errorf("%w: reference manifest has no bytes to assemble", ErrInvalidPayload)
	}
	if len(chunks) != m.ChunkCount {
		return nil, fmt.Errorf("%w: %d chunks present, manifest declares %d", ErrInvalidPayload, len(chunks), m.ChunkCount)
	}
	var buf bytes.Buffer
	for i := 0; i < m.ChunkCount; i++ {
		chunk, ok := chunks[i]
		if !ok {
			return nil, fmt.Errorf("%w: chunk %d missing", ErrInvalidPayload, i)
		}
		if chunk.ArtifactID != m.ArtifactID || chunk.Index != i {
			return nil, fmt.Errorf("%w: chunk %d belongs to another artifact", ErrInvalidPayload, i)
		}
		if err := chunk.Validate(); err != nil {
			return nil, err
		}
		want := ChunkBytes
		if i == m.ChunkCount-1 {
			want = int(m.Size) - i*ChunkBytes
		}
		if len(chunk.Data) != want {
			return nil, fmt.Errorf("%w: chunk %d is %d bytes, want %d", ErrInvalidPayload, i, len(chunk.Data), want)
		}
		buf.Write(chunk.Data)
	}
	data := buf.Bytes()
	if int64(len(data)) != m.Size || HashBytes(data) != m.SHA256 {
		return nil, fmt.Errorf("%w: assembled bytes do not match manifest size/hash", ErrInvalidPayload)
	}
	if err := validateContent(data); err != nil {
		return nil, err
	}
	return data, nil
}

// SafeJoin joins name under root, refusing anything that would
// land outside root. ValidateName already does not accept traversal; this
// is the second lock at the filesystem boundary.
func SafeJoin(root, name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(absRoot, filepath.FromSlash(name))
	rel, err := filepath.Rel(absRoot, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: name %q escapes the files root", ErrInvalidPayload, name)
	}
	return joined, nil
}

// WriteAssembled writes verified bytes under root/name (0600,
// directories 0700), refusing symlinked path components and
// keeping the existing file instead of overwriting different existing content (ErrConflict);
// rewriting identical content is a no-op success.
func WriteAssembled(root, name string, data []byte) error {
	target, err := SafeJoin(root, name)
	if err != nil {
		return err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return err
	}
	// Walk/create each directory component under the root,
	// refusing a symlink at any step: a planted link must not
	// redirect the write outside.
	dir := absRoot
	parts := strings.Split(filepath.Dir(filepath.FromSlash(name)), string(filepath.Separator))
	if !(len(parts) == 1 && parts[0] == ".") {
		for _, part := range parts {
			dir = filepath.Join(dir, part)
			info, err := os.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				if err := os.Mkdir(dir, 0o700); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: path component %q is not a plain directory", ErrInvalidPayload, part)
			}
		}
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: existing %q is not a plain file", ErrConflict, name)
		}
		existing, err := os.ReadFile(target)
		if err != nil {
			return err
		}
		if bytes.Equal(existing, data) {
			return nil
		}
		return fmt.Errorf("%w: %q already holds different content", ErrConflict, name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".bridge-file-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Link-then-remove keeps the no-overwrite rule atomic-ish: if
	// the target appeared meanwhile, Link fails instead of
	// clobbering it.
	if err := os.Link(tmpName, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			existing, readErr := os.ReadFile(target)
			if readErr == nil && bytes.Equal(existing, data) {
				return nil
			}
			return fmt.Errorf("%w: %q already holds different content", ErrConflict, name)
		}
		return err
	}
	return nil
}

func decodeStrict(payload []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data after payload", ErrInvalidPayload)
	}
	return nil
}

// MarshalManifest renders a validated manifest payload.
func MarshalManifest(m Manifest) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// MarshalChunk renders a validated chunk payload.
func MarshalChunk(c Chunk) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

// MarshalRequest renders a validated request payload.
func MarshalRequest(r Request) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// ParseManifest strictly decodes and validates a manifest payload.
func ParseManifest(payload []byte) (Manifest, error) {
	var m Manifest
	if err := decodeStrict(payload, &m); err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// ParseChunk strictly decodes and validates a chunk payload.
func ParseChunk(payload []byte) (Chunk, error) {
	var c Chunk
	if err := decodeStrict(payload, &c); err != nil {
		return Chunk{}, err
	}
	if err := c.Validate(); err != nil {
		return Chunk{}, err
	}
	return c, nil
}

// ParseRequest strictly decodes and validates a request payload.
func ParseRequest(payload []byte) (Request, error) {
	var r Request
	if err := decodeStrict(payload, &r); err != nil {
		return Request{}, err
	}
	if err := r.Validate(); err != nil {
		return Request{}, err
	}
	return r, nil
}

// ValidatePayload enforces the file shapes at whichever end can
// read the sealed payload, mirroring memory.ValidatePayload.
// Non-file types pass: they are not this package's business.
func ValidatePayload(typ protocol.MessageType, payload []byte) error {
	switch typ {
	case protocol.MessageFileManifest:
		_, err := ParseManifest(payload)
		return err
	case protocol.MessageFileChunk:
		_, err := ParseChunk(payload)
		return err
	case protocol.MessageFileRequest:
		_, err := ParseRequest(payload)
		return err
	}
	return nil
}
