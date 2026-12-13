package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"muse-maestro-bridge/internal/update"
)

// Task 13 client CLI: pin the separate update key and verify
// signed updates before installing anything. Verification is
// against the pin stored at init (or explicitly replaced from a
// fresh owner install prompt); unknown-source updates never pass.

func readUpdatePublic(path string) (update.Public, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return update.Public{}, err
	}
	var pub update.Public
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pub); err != nil {
		return update.Public{}, fmt.Errorf("parse update public key %s: %w", path, err)
	}
	return pub, nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func (c *cliEnv) cmdUpdatePin(args []string) error {
	fs := c.flags("update-pin")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	pubFile := fs.String("update-public-file", "", "update public key JSON from the install prompt")
	fingerprint := fs.String("update-fingerprint", "", "pinned update fingerprint from the install prompt")
	replace := fs.Bool("replace", false, "replace an existing pin (fresh owner install prompt only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pubFile == "" || *fingerprint == "" {
		return fmt.Errorf("--update-public-file and --update-fingerprint are required")
	}
	pub, err := readUpdatePublic(*pubFile)
	if err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	if err := cl.PinUpdateKey(pub, *fingerprint, *replace); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "update key pinned: %s\n", *fingerprint)
	return nil
}

func (c *cliEnv) cmdUpdateVerify(args []string) error {
	fs := c.flags("update-verify")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	manifestFile := fs.String("manifest", "", "signed manifest JSON")
	var artifacts stringList
	fs.Var(&artifacts, "artifact", "name=path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifestFile == "" || len(artifacts) == 0 {
		return fmt.Errorf("--manifest and at least one --artifact name=path are required")
	}
	raw, err := os.ReadFile(*manifestFile)
	if err != nil {
		return err
	}
	manifest, err := update.DecodeManifest(raw)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for _, pair := range artifacts {
		name, path, ok := strings.Cut(pair, "=")
		if !ok || name == "" || path == "" {
			return fmt.Errorf("artifact %q: want name=path", pair)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[name] = data
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	if err := cl.VerifyUpdate(manifest, files); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "update verified: %s %s (rollback=%v); announce to the owner, then install and re-announce the new skill version\n",
		manifest.Kind, manifest.Version, manifest.Rollback)
	return nil
}
