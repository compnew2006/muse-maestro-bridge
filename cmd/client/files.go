package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"muse-maestro-bridge/internal/files"
)

// Artifact commands (Task 10): upload to the maestro canonical
// home, register a reference for oversize artifacts, request a
// distribution back, and list what has assembled locally.

func (c *cliEnv) cmdFileUpload(args []string) error {
	fs := c.flags("file-upload")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	artifact := fs.String("artifact", "", "artifact id")
	name := fs.String("name", "", "artifact name (relative path; default: file base name)")
	base := fs.Int("base", 0, "canonical version this edit is based on (0 = new)")
	task := fs.String("task", "", "task id this artifact belongs to")
	path := fs.String("path", "", "local file to upload")
	key := fs.String("idempotency-key", "", "upload idempotency prefix (required)")
	wait := fs.Duration("wait", 60*time.Second, "wait for maestro allocation/completion notices")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *artifact == "" || *path == "" || *key == "" {
		return fmt.Errorf("--artifact, --path and --idempotency-key are required")
	}
	info, err := os.Stat(*path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", *path)
	}
	if info.Size() > files.MaxTransferBytes {
		return fmt.Errorf("%s is %d bytes, over the %d transfer cap; use file-reference",
			*path, info.Size(), files.MaxTransferBytes)
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	artifactName := *name
	if artifactName == "" {
		artifactName = filepath.Base(*path)
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	notice, err := cl.UploadArtifact(c.ctx, *artifact, artifactName, *base, *task, data, *key, *wait)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "artifact %s version=%d state=%s conflict=%v sha256=%s\n",
		notice.ArtifactID, notice.Version, notice.State, notice.Conflict, files.HashBytes(data))
	return nil
}

func (c *cliEnv) cmdFileReference(args []string) error {
	fs := c.flags("file-reference")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	artifact := fs.String("artifact", "", "artifact id")
	name := fs.String("name", "", "artifact name (relative path)")
	base := fs.Int("base", 0, "canonical version this edit is based on (0 = new)")
	task := fs.String("task", "", "task id this artifact belongs to")
	size := fs.Int64("size", -1, "declared size in bytes")
	sha := fs.String("sha256", "", "hex SHA-256 of the referenced bytes")
	locator := fs.String("reference", "", "https URL (no credentials) or repo: locator")
	key := fs.String("idempotency-key", "", "upload idempotency prefix (required)")
	wait := fs.Duration("wait", 60*time.Second, "wait for maestro allocation notice")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *artifact == "" || *name == "" || *size < 0 || *sha == "" || *locator == "" || *key == "" {
		return fmt.Errorf("--artifact, --name, --size, --sha256, --reference and --idempotency-key are required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	notice, err := cl.ReferenceArtifact(c.ctx, *artifact, *name, *base, *task,
		*size, *sha, *locator, *key, *wait)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "artifact %s version=%d state=%s conflict=%v reference=%s\n",
		notice.ArtifactID, notice.Version, notice.State, notice.Conflict, *locator)
	return nil
}

func (c *cliEnv) cmdFileRequest(args []string) error {
	fs := c.flags("file-request")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	artifact := fs.String("artifact", "", "artifact id")
	version := fs.Int("version", 0, "version to fetch (0 = canonical)")
	key := fs.String("idempotency-key", "", "request idempotency key (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *artifact == "" || *key == "" {
		return fmt.Errorf("--artifact and --idempotency-key are required")
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	result, err := cl.RequestArtifact(c.ctx, *artifact, *version, *key)
	if err != nil {
		return err
	}
	state := "queued"
	if result.Sent {
		state = "sent"
	}
	fmt.Fprintf(c.stdout, "requested artifact %s v%d (%s); distribution assembles under %s\n",
		*artifact, *version, state, cl.FilesRoot())
	return nil
}

func (c *cliEnv) cmdFileList(args []string) error {
	fs := c.flags("file-list")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath)
	if err != nil {
		return err
	}
	defer cl.Close()
	received, err := cl.ReceivedArtifacts()
	if err != nil {
		return err
	}
	if len(received) == 0 {
		fmt.Fprintln(c.stdout, "no received artifacts")
		return nil
	}
	for _, r := range received {
		fmt.Fprintf(c.stdout, "%s v%d %q %s %s size=%d sha256=%s",
			r.ArtifactID, r.Version, r.Name, r.Mode, r.State, r.Size, r.SHA256)
		if r.Path != "" {
			fmt.Fprintf(c.stdout, " path=%s", r.Path)
		}
		if r.Reference != "" {
			fmt.Fprintf(c.stdout, " reference=%s", r.Reference)
		}
		if r.Reason != "" {
			fmt.Fprintf(c.stdout, " reason=%q", r.Reason)
		}
		fmt.Fprintln(c.stdout)
	}
	return nil
}
