// Package update implements signed skill/client updates
// (ADR-0006 §3, Task 13): a dedicated Ed25519 update key, separate
// from the maestro's daily identity key, signs a manifest naming
// the version and the SHA-256 of every artifact. Members pin the
// update key's fingerprint from the owner's install prompt and
// decline unsigned, unknown-source, tampered, expired, or
// downgrading updates; a downgrade is accepted only as a signed,
// announced rollback. The private update key lives only on the
// maestro account, outside the repo, 0600, and never travels over
// the bridge — only manifests and public material do.
package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
)

var (
	ErrPinMismatch      = errors.New("update: signer fingerprint does not match the pinned update key")
	ErrBadSignature     = errors.New("update: manifest signature invalid")
	ErrArtifactMismatch = errors.New("update: artifact hash/size does not match the signed manifest")
	ErrDowngrade        = errors.New("update: version is older than installed and not a signed rollback")
	ErrExpired          = errors.New("update: manifest expired")
	ErrInvalidManifest  = errors.New("update: invalid manifest")
)

// Key is the private update-signing key.
type Key struct{ priv ed25519.PrivateKey }

// Public is the public update key members pin by fingerprint.
type Public struct {
	PublicKey []byte `json:"public_key"`
}

func GenerateKey() (*Key, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Key{priv: priv}, nil
}

func (k *Key) Public() Public {
	return Public{PublicKey: append([]byte(nil), k.priv.Public().(ed25519.PublicKey)...)}
}

func (p Public) Validate() error {
	if len(p.PublicKey) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: public key size %d", ErrInvalidManifest, len(p.PublicKey))
	}
	return nil
}

// Fingerprint is the grouped SHA-256 the owner pins in the install
// prompt, same presentation as identity fingerprints.
func (p Public) Fingerprint() string {
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/update-key-fingerprint/v1\n"))
	fmt.Fprintf(h, "%d:", len(p.PublicKey))
	h.Write(p.PublicKey)
	raw := strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	groups := make([]string, 0, len(raw)/4)
	for i := 0; i < len(raw); i += 4 {
		groups = append(groups, raw[i:i+4])
	}
	return strings.Join(groups, "-")
}

type privateWire struct {
	Version     int    `json:"v"`
	PrivateKey  []byte `json:"update_private_key"`
	Fingerprint string `json:"fingerprint"`
}

func (k *Key) ExportPrivate() ([]byte, error) {
	return json.MarshalIndent(privateWire{
		Version: 1, PrivateKey: k.priv, Fingerprint: k.Public().Fingerprint(),
	}, "", "  ")
}

func ImportPrivate(raw []byte) (*Key, error) {
	var wire privateWire
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("update: import key: %w", err)
	}
	if dec.More() {
		return nil, errors.New("update: import key: trailing data")
	}
	if wire.Version != 1 || len(wire.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("update: import key: bad version or key size")
	}
	key := &Key{priv: ed25519.PrivateKey(wire.PrivateKey)}
	if wire.Fingerprint != key.Public().Fingerprint() {
		return nil, errors.New("update: import key: fingerprint does not match key")
	}
	return key, nil
}

// Artifact is one signed file in a manifest.
type Artifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest is the signed update announcement. Kind is "skill",
// "client", or "maestro". Rollback marks a signed, owner-announced
// downgrade — the only way an older version may install.
type Manifest struct {
	Version           string     `json:"version"`
	Kind              string     `json:"kind"`
	IssuedAt          time.Time  `json:"issued_at"`
	ExpiresAt         time.Time  `json:"expires_at"`
	Rollback          bool       `json:"rollback,omitempty"`
	Artifacts         []Artifact `json:"artifacts"`
	SignerFingerprint string     `json:"signer_fingerprint"`
	Signature         []byte     `json:"signature"`
}

func validKind(kind string) bool {
	return kind == "skill" || kind == "client" || kind == "maestro"
}

func validArtifactName(name string) bool {
	if name == "" || len(name) > 128 || strings.Contains(name, "..") ||
		strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	return true
}

// NewManifest hashes files into an unsigned manifest.
func NewManifest(kind, version string, files map[string][]byte, issued, expires time.Time, rollback bool) (Manifest, error) {
	if !validKind(kind) {
		return Manifest{}, fmt.Errorf("%w: kind %q", ErrInvalidManifest, kind)
	}
	if _, ok := protocol.ParseSkillVersion(version); !ok {
		return Manifest{}, fmt.Errorf("%w: version %q", ErrInvalidManifest, version)
	}
	if len(files) == 0 || len(files) > 64 {
		return Manifest{}, fmt.Errorf("%w: %d artifacts", ErrInvalidManifest, len(files))
	}
	if expires.IsZero() {
		return Manifest{}, fmt.Errorf("%w: no expiry (a manifest must expire)", ErrInvalidManifest)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		if !validArtifactName(name) {
			return Manifest{}, fmt.Errorf("%w: artifact name %q", ErrInvalidManifest, name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	m := Manifest{Version: version, Kind: kind, IssuedAt: issued.UTC(), ExpiresAt: expires.UTC(), Rollback: rollback}
	for _, name := range names {
		sum := sha256.Sum256(files[name])
		m.Artifacts = append(m.Artifacts, Artifact{
			Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(files[name])),
		})
	}
	return m, nil
}

func (m Manifest) canonical() []byte {
	var b bytes.Buffer
	b.WriteString("muse-maestro-bridge/update-manifest/v1\n")
	field := func(s string) { fmt.Fprintf(&b, "%d:%s\n", len(s), s) }
	field(m.Kind)
	field(m.Version)
	field(m.IssuedAt.UTC().Format(time.RFC3339Nano))
	field(m.ExpiresAt.UTC().Format(time.RFC3339Nano))
	if m.Rollback {
		field("rollback")
	} else {
		field("forward")
	}
	field(m.SignerFingerprint)
	arts := append([]Artifact(nil), m.Artifacts...)
	sort.Slice(arts, func(i, j int) bool { return arts[i].Name < arts[j].Name })
	for _, a := range arts {
		field(a.Name)
		field(a.SHA256)
		field(fmt.Sprint(a.Size))
	}
	return b.Bytes()
}

// Sign stamps the signer fingerprint and signs the manifest.
func Sign(key *Key, m Manifest) (Manifest, error) {
	if key == nil {
		return Manifest{}, errors.New("update: nil key")
	}
	m.SignerFingerprint = key.Public().Fingerprint()
	m.Signature = ed25519.Sign(key.priv, m.canonical())
	return m, nil
}

func EncodeManifest(m Manifest) ([]byte, error) { return json.MarshalIndent(m, "", "  ") }

func DecodeManifest(raw []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	if dec.More() {
		return Manifest{}, fmt.Errorf("%w: trailing data", ErrInvalidManifest)
	}
	return m, nil
}

// VerifyManifest checks a manifest without artifact files:
// pinned signer, shape, Ed25519 signature, expiry, and issue
// time. The maestro broadcast gate uses it on the published
// manifest before any update task goes out, so a manifest a
// member would refuse never gets broadcast.
func VerifyManifest(pub Public, pinnedFingerprint string, m Manifest, now time.Time) error {
	if err := pub.Validate(); err != nil {
		return err
	}
	if pinnedFingerprint == "" || normalizeFP(pinnedFingerprint) != normalizeFP(pub.Fingerprint()) ||
		normalizeFP(m.SignerFingerprint) != normalizeFP(pub.Fingerprint()) {
		return ErrPinMismatch
	}
	if !validKind(m.Kind) {
		return fmt.Errorf("%w: kind %q", ErrInvalidManifest, m.Kind)
	}
	if _, ok := protocol.ParseSkillVersion(m.Version); !ok {
		return fmt.Errorf("%w: version %q", ErrInvalidManifest, m.Version)
	}
	if len(m.Artifacts) == 0 || len(m.Artifacts) > 64 {
		return fmt.Errorf("%w: %d artifacts", ErrInvalidManifest, len(m.Artifacts))
	}
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if !validArtifactName(a.Name) || seen[a.Name] || a.Size <= 0 ||
			len(a.SHA256) != 64 {
			return fmt.Errorf("%w: artifact %q", ErrInvalidManifest, a.Name)
		}
		if _, err := hex.DecodeString(a.SHA256); err != nil {
			return fmt.Errorf("%w: artifact %q hash", ErrInvalidManifest, a.Name)
		}
		seen[a.Name] = true
	}
	if m.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: no expiry (a manifest must expire)", ErrInvalidManifest)
	}
	if len(m.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(pub.PublicKey), m.canonical(), m.Signature) {
		return ErrBadSignature
	}
	if !now.UTC().Before(m.ExpiresAt) {
		return ErrExpired
	}
	if m.IssuedAt.After(now.UTC().Add(24 * time.Hour)) {
		return fmt.Errorf("%w: issued in the future", ErrInvalidManifest)
	}
	return nil
}

func normalizeFP(fp string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(fp))
}

// Verify checks, in order: pinned signer, manifest shape (at
// least one artifact, an expiry — an empty or never-expiring
// manifest is invalid even when validly signed), signature,
// expiry, downgrade rule, and exact artifact set/hashes.
// currentVersion may be empty (fresh install); a non-empty
// unparseable current version fails closed instead of skipping
// the downgrade check (a signed rollback still passes: it is
// the authorized downgrade path). Nothing installs on any error.
func Verify(pub Public, pinnedFingerprint string, m Manifest, currentVersion string, files map[string][]byte, now time.Time) error {
	if err := pub.Validate(); err != nil {
		return err
	}
	if pinnedFingerprint == "" || normalizeFP(pinnedFingerprint) != normalizeFP(pub.Fingerprint()) ||
		normalizeFP(m.SignerFingerprint) != normalizeFP(pub.Fingerprint()) {
		return ErrPinMismatch
	}
	if !validKind(m.Kind) {
		return fmt.Errorf("%w: kind %q", ErrInvalidManifest, m.Kind)
	}
	if _, ok := protocol.ParseSkillVersion(m.Version); !ok {
		return fmt.Errorf("%w: version %q", ErrInvalidManifest, m.Version)
	}
	if len(m.Artifacts) == 0 || len(m.Artifacts) > 64 {
		return fmt.Errorf("%w: %d artifacts", ErrInvalidManifest, len(m.Artifacts))
	}
	if m.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: no expiry (a manifest must expire)", ErrInvalidManifest)
	}
	if len(m.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(pub.PublicKey), m.canonical(), m.Signature) {
		return ErrBadSignature
	}
	if !now.UTC().Before(m.ExpiresAt) {
		return ErrExpired
	}
	if m.IssuedAt.After(now.UTC().Add(24 * time.Hour)) {
		return fmt.Errorf("%w: issued in the future", ErrInvalidManifest)
	}
	if currentVersion != "" && !m.Rollback {
		cmp, ok := protocol.CompareSkillVersions(m.Version, currentVersion)
		if !ok {
			return fmt.Errorf("%w: current version %q unparseable, downgrade check cannot pass", ErrDowngrade, currentVersion)
		}
		if cmp < 0 {
			return fmt.Errorf("%w: %s < %s", ErrDowngrade, m.Version, currentVersion)
		}
	}
	if len(files) != len(m.Artifacts) {
		return fmt.Errorf("%w: %d files for %d signed artifacts", ErrArtifactMismatch, len(files), len(m.Artifacts))
	}
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if !validArtifactName(a.Name) || seen[a.Name] {
			return fmt.Errorf("%w: artifact %q", ErrInvalidManifest, a.Name)
		}
		seen[a.Name] = true
		data, ok := files[a.Name]
		if !ok {
			return fmt.Errorf("%w: missing %s", ErrArtifactMismatch, a.Name)
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != a.Size || hex.EncodeToString(sum[:]) != strings.ToLower(a.SHA256) {
			return fmt.Errorf("%w: %s", ErrArtifactMismatch, a.Name)
		}
	}
	return nil
}
