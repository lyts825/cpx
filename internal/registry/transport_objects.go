package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/platform"
)

func (s *Snapshot) importPort(version Version, stage string) error {
	id := version.id(s.Name)
	if err := s.store.copyLocalRecipe(version.PortTreeSHA256, stage); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if version.PortArchiveSHA256 == "" {
		return s.store.missing(id, "recipe tree", version.PortTreeSHA256)
	}
	wire, err := s.store.portArchive(s.Name, id, version.PortArchiveSHA256, version.PortTreeSHA256)
	if err != nil {
		return err
	}
	input, err := openRegular(filepath.Dir(wire), filepath.Base(wire))
	if err != nil {
		return err
	}
	defer input.Close()
	if err := unpackSparsePort(s.store.ctx, input, stage, version.PortArchiveSHA256, version.PortTreeSHA256); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: recipe archive %s: %w", version.PortArchiveSHA256, err)
	}
	return nil
}

func (s *Store) copyLocalRecipe(digest, stage string) error {
	if s.local == "" {
		return fs.ErrNotExist
	}
	root, err := os.OpenRoot(s.local)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Join("ports", digest)
	for _, current := range []string{"ports", name} {
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid recipe directory %s", filepath.Join(s.local, current))
		}
	}
	localPort, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer localPort.Close()
	return copyPort(localPort.FS(), stage)
}

func (s *Store) portArchive(registry, owner, digest, treeDigest string) (string, error) {
	const family, kind, archiveName = "port-archives", "recipe archive", "archive"
	dest := filepath.Join(s.cache, family, digest)
	archive := filepath.Join(dest, archiveName)
	verify := func(dir string) error {
		file, err := openRegular(dir, archiveName)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if info.Size() > maxSparsePortInput {
			return fmt.Errorf("recipe archive exceeds %d bytes", int64(maxSparsePortInput))
		}
		actual, _, err := hashSourceArchive(file)
		if err == nil && actual != digest {
			err = fmt.Errorf("recipe archive SHA-256 mismatch: expected %s, got %s", digest, actual)
		}
		return err
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return archive, err
	}
	path := sparsePortPath(treeDigest)
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(registry, family, owner, kind, digest, path, []string{path}, nil, maxSparsePortInput, false, filepath.Join(stage, archiveName))
	}, platform.RemoveAll)
	return archive, err
}

// fetchBlob runs under the publication lease of the receiving object. A local
// directory or an imported ZIP mirrors both sparse and legacy object paths.
func (s *Store) fetchBlob(registry, family, owner, kind, digest, path string, local, upstream []string, limit int64, allowEmpty bool, destination string) error {
	request := FetchRequest{URLs: local, SHA256: digest, MaxBytes: limit, AllowEmpty: allowEmpty, Label: owner + " " + kind}
	if s.local != "" {
		var transport ObjectTransport = directoryTransport{root: s.local}
		if _, err := transport.Fetch(s.ctx, request, destination); !errors.Is(err, ErrDownloadNotFound) {
			return err
		}
	}
	if s.transport == nil || !s.policy.Fetch {
		return s.missing(owner, kind, digest)
	}
	endpoint, err := s.endpoint(registry, path)
	if err != nil {
		return err
	}
	request.URLs = nil
	if endpoint != "" {
		request.URLs = append(request.URLs, endpoint)
	}
	for _, original := range upstream {
		if rewritten := s.config.RewriteURL(original); !slices.Contains(request.URLs, rewritten) {
			request.URLs = append(request.URLs, rewritten)
		}
	}
	if len(request.URLs) == 0 {
		return s.missing(owner, kind, digest)
	}
	partialDir := filepath.Join(s.cache, "downloads", family, digest)
	request.PartialPath = filepath.Join(partialDir, "body.part")
	defer os.Remove(partialDir) // Keep a resumable partial when the directory is non-empty.
	_, err = s.transport.Fetch(s.ctx, request, destination)
	if errors.Is(err, ErrDownloadNotFound) {
		return s.missing(owner, kind, digest)
	}
	return err
}
