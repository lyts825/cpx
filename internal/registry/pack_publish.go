package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/platform"
)

func sparseConfigName(body []byte) (string, error) {
	var identity struct {
		Name    string `json:"name"`
		Payload []byte `json:"payload"`
	}
	if err := json.Unmarshal(body, &identity); err != nil {
		return "", err
	}
	if identity.Payload != nil {
		payload := identity.Payload
		identity.Name = ""
		if err := json.Unmarshal(payload, &identity); err != nil {
			return "", err
		}
	}
	if !isRegistryName(identity.Name) {
		return "", fmt.Errorf("invalid registry identity")
	}
	return identity.Name, nil
}

func rejectConflictingSparsePublication(mirror, name string) error {
	body, err := readMetadataFile(mirror, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	registry, err := sparseConfigName(body)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	if registry == name {
		return fmt.Errorf("USAGE: registry %q already uses the sparse format; use cpx registry pack", name)
	}
	return nil
}

func (p *sparsePack) publish(ctx context.Context, mirror, work string) (_ PackPublication, resultErr error) {
	parent := filepath.Dir(mirror)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return PackPublication{}, err
	}
	if current, err := platform.CanonicalPath(parent); err != nil || !sameOfflinePath(parent, current) {
		return PackPublication{}, fmt.Errorf("ARTIFACT_UNTRUSTED: registry output parent changed")
	}
	info, err := os.Lstat(mirror)
	newMirror := errors.Is(err, fs.ErrNotExist)
	if err != nil && !newMirror {
		return PackPublication{}, err
	}
	lockDir := mirror
	if newMirror {
		lockDir = parent
	} else if !info.IsDir() {
		return PackPublication{}, fmt.Errorf("ARTIFACT_UNTRUSTED: sparse registry output must be a regular directory")
	}
	release, acquired, err := platform.TryDirectoryLease(lockDir)
	if err != nil {
		return PackPublication{}, err
	}
	if !acquired {
		return PackPublication{}, fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", lockDir)
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	if newMirror {
		return p.publishNewMirror(ctx, parent, mirror, work)
	}
	root, err := openPublicationRoot(mirror, info)
	if err != nil {
		return PackPublication{}, err
	}
	defer root.Close()
	return p.publishInto(ctx, root, mirror, mirror, work)
}

func openPublicationRoot(mirror string, info fs.FileInfo) (*os.Root, error) {
	root, err := os.OpenRoot(mirror)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: sparse registry output changed")
	}
	return root, nil
}

func (p *sparsePack) publishNewMirror(ctx context.Context, parent, mirror, work string) (_ PackPublication, resultErr error) {
	if _, err := os.Lstat(mirror); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return PackPublication{}, err
		}
		return PackPublication{}, fmt.Errorf("WORKSPACE_BUSY: registry output appeared while opening %s", mirror)
	}
	staging, err := os.MkdirTemp(parent, ".cpx-pack-")
	if err != nil {
		return PackPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(staging)) }()
	if err := os.Chmod(staging, 0o755); err != nil {
		return PackPublication{}, err
	}
	root, err := os.OpenRoot(staging)
	if err != nil {
		return PackPublication{}, err
	}
	result, err := p.publishInto(ctx, root, staging, mirror, work)
	if err := errors.Join(err, root.Close()); err != nil {
		return PackPublication{}, err
	}
	if err := ctx.Err(); err != nil {
		return PackPublication{}, err
	}
	return result, platform.PublishNewDirectory(staging, mirror)
}

func (p *sparsePack) readConfig(path string) (sparseConfigDocument, []byte, error) {
	body, err := readMetadataFile(path, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		if p.name == "" {
			p.name = "local"
		}
		return sparseConfigDocument{Format: 1, Name: p.name, TrustedKeys: p.trusted, RequireSignature: p.key != nil}, nil, nil
	}
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	name, err := sparseConfigName(body)
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	if p.name != "" && p.name != name {
		return sparseConfigDocument{}, nil, fmt.Errorf("USAGE: output registry is named %q", name)
	}
	p.name = name
	subject := SignatureSubject{Kind: "config", Registry: name, Identity: "config.json"}
	payload, signed, err := VerifyEnvelope(subject, body, p.policy, maxSparseConfig)
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	var config sparseConfigDocument
	if err := parseSparseConfig(payload, name, &config); err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	if signed && (config.TrustedKeys[p.keyID] != p.trusted[p.keyID] || config.SignatureThreshold > 1) ||
		!signed && (config.RequireSignature || config.TrustedKeys != nil || config.SignatureThreshold != 0) {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing registry signing policy does not allow this publisher")
	}
	return config, body, nil
}

func (p *sparsePack) publishInto(ctx context.Context, root *os.Root, destination, mirror, work string) (_ PackPublication, resultErr error) {
	config, existingConfig, err := p.readConfig(destination)
	if err != nil {
		return PackPublication{}, err
	}
	if _, err := root.Lstat(filepath.Join("registries", p.name, "index.json")); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return PackPublication{}, err
		}
		return PackPublication{}, fmt.Errorf("USAGE: registry %q already uses the legacy format; use cpx registry publish or choose a new sparse registry directory", p.name)
	}
	port, err := prepareAuthorPort(ctx, work, p.options.Directory, p.options.Source, p)
	if err != nil {
		return PackPublication{}, err
	}
	wire := filepath.Join(work, "sparse-port.tar.zst")
	if err := platform.AtomicWrite(wire, 0o644, func(output io.Writer) error {
		digest, err := packSparsePort(ctx, output, port.recipe, port.PortTreeSHA256)
		port.PortArchiveSHA256 = digest
		return err
	}); err != nil {
		return PackPublication{}, err
	}
	var proof []byte
	if p.key != nil {
		proof, err = SignPortMetadata(p.name, port.Version, p.key)
		if err != nil {
			return PackPublication{}, err
		}
		port.PortProofSHA256 = digestBytes(proof)
	}
	indexPath := sparseIndexPath(port.Name)
	previous, index, err := p.updateIndex(destination, indexPath, port.Version, port.summary)
	if err != nil {
		return PackPublication{}, err
	}
	configBytes := existingConfig
	if !slices.Contains(config.Packages, port.Name) {
		config.Packages = append(config.Packages, port.Name)
		slices.Sort(config.Packages)
		configBytes, err = p.encodeMetadata("config", "config.json", config, maxSparseConfig)
		if err != nil {
			return PackPublication{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return PackPublication{}, err
	}
	stage := ".cpx-pack-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return PackPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.RemoveAll(stage)) }()
	for _, object := range port.objects {
		path := filepath.FromSlash(sparseArchivePath(object.digest))
		if err := publishSparseObject(ctx, root, destination, stage, object, path); err != nil {
			return PackPublication{}, err
		}
	}
	object := preparedSourceObject{path: wire, digest: port.PortArchiveSHA256}
	if err := publishSparseObject(ctx, root, destination, stage, object, filepath.FromSlash(sparsePortPath(port.PortTreeSHA256))); err != nil {
		return PackPublication{}, err
	}
	if p.key != nil {
		for _, data := range append([][]byte{configBytes, index, proof}, p.receiptProofs...) {
			path := filepath.FromSlash(SignatureProofPath(digestBytes(data)))
			if err := publishSparseProof(root, destination, stage, path, data); err != nil {
				return PackPublication{}, err
			}
		}
	}
	if err := publishSparseIndex(ctx, root, destination, stage, indexPath, previous, index, existingConfig, configBytes); err != nil {
		return PackPublication{}, err
	}
	return PackPublication{Publication: Publication{Registry: p.name, SnapshotSHA256: digestBytes(configBytes),
		Version: port.Version, PatchedTreeSHA256: port.patchedTree}, Path: mirror, IndexSHA256: digestBytes(index),
		SigningKey: p.keyID, Artifacts: port.artifacts}, nil
}

func publishSparseObject(ctx context.Context, root *os.Root, destination, stage string, object preparedSourceObject, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureSparseParents(root, path); err != nil {
		return err
	}
	return publishMirrorObjectAt(root, destination, stage, object, path)
}

func ensureSparseParents(root *os.Root, path string) error {
	dir := filepath.Dir(path)
	if dir == "." {
		return nil
	}
	if err := ensureSparseParents(root, dir); err != nil {
		return err
	}
	return ensureMirrorDirectory(root, dir)
}

func publishSparseProof(root *os.Root, destination, stage, path string, body []byte) error {
	if err := ensureSparseParents(root, path); err != nil {
		return err
	}
	previous, err := readMetadataFile(destination, filepath.ToSlash(path), int64(len(body)))
	if err == nil {
		if !bytes.Equal(previous, body) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: existing signature proof SHA-256 mismatch")
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing signature proof: %w", err)
	}
	pending := filepath.Join(stage, "proof")
	if err := stageMirrorFile(root, pending, bytes.NewReader(body), 0o644); err != nil {
		return err
	}
	return renameMirrorPath(root, pending, path)
}

func (p *sparsePack) encodeMetadata(kind, identity string, doc any, maxBytes int64) ([]byte, error) {
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("sparse %s exceeds %d bytes", kind, maxBytes)
	}
	if p.key != nil {
		return SignEnvelope(SignatureSubject{Kind: kind, Registry: p.name, Identity: identity}, body, p.key)
	}
	return body, nil
}

func (p *sparsePack) readIndex(destination, path, name string) (sparseIndexDocument, []byte, error) {
	index := sparseIndexDocument{Format: 1, Name: name}
	previous, err := readMetadataFile(destination, path, signedSize(maxSparseIndex))
	if err != nil {
		return index, nil, err
	}
	subject := SignatureSubject{Kind: "index", Registry: p.name, Identity: name}
	payload, _, err := VerifyEnvelope(subject, previous, p.policy, maxSparseIndex)
	if err == nil {
		err = decodeRegistryJSON(payload, &index)
	}
	if err == nil && (index.Format != 1 || index.Name != name || index.Versions == nil) {
		err = errors.New("invalid package name, format or versions")
	}
	if err == nil {
		_, err = parseIndexVersions(p.name, name, index.Versions, true)
	}
	if err == nil {
		err = validateCatalogSummaries(index.Versions, index.Summaries)
	}
	if err != nil {
		return index, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse index %q: %w", name, err)
	}
	return index, previous, nil
}

func (p *sparsePack) updateIndex(destination, path string, version Version, summary CatalogSummary) ([]byte, []byte, error) {
	index, previous, err := p.readIndex(destination, path, version.Name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, prior := range index.Versions {
		if prior.Version != version.Version || prior.Revision != version.Revision {
			continue
		}
		prior.Yanked = false
		if prior != version {
			return nil, nil, fmt.Errorf("VERSION_CONFLICT: %s has other content; choose a new revision", version.id(p.name))
		}
		return previous, previous, nil
	}
	index.Versions = append(index.Versions, version)
	if index.Summaries == nil {
		index.Summaries = make(map[string]CatalogSummary)
	}
	index.Summaries[summaryVersionKey(version)] = summary
	if _, err := parseIndexVersions(p.name, version.Name, index.Versions, true); err != nil {
		return nil, nil, err
	}
	if err := validateCatalogSummaries(index.Versions, index.Summaries); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(index.Versions, compareVersions)
	body, err := p.encodeMetadata("index", version.Name, index, maxSparseIndex)
	return previous, body, err
}

func publishSparseIndex(ctx context.Context, root *os.Root, destination, stage, indexPath string, previous, index, oldConfig, config []byte) error {
	indexPath = filepath.FromSlash(indexPath)
	updateIndex, updateConfig := !bytes.Equal(previous, index), !bytes.Equal(oldConfig, config)
	indexPending, configPending := filepath.Join(stage, "index.json"), filepath.Join(stage, "config.json")
	if updateIndex {
		if err := ensureSparseParents(root, indexPath); err != nil {
			return err
		}
		if err := stageMirrorFile(root, indexPending, bytes.NewReader(index), 0o644); err != nil {
			return err
		}
	}
	if updateConfig {
		if err := stageMirrorFile(root, configPending, bytes.NewReader(config), 0o644); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if updateIndex {
		if err := renameMirrorPath(root, indexPending, indexPath); err != nil {
			if updateConfig {
				if visible, readErr := readMetadataFile(destination, filepath.ToSlash(indexPath), signedSize(maxSparseIndex)); readErr == nil && bytes.Equal(visible, index) {
					err = errors.Join(err, restoreSparseIndex(root, indexPending, indexPath, previous))
				}
			}
			return err
		}
	}
	if !updateConfig {
		return nil
	}
	err := renameMirrorPath(root, configPending, "config.json")
	if err == nil || !updateIndex {
		return err
	}
	// A sync error can occur after the new config is visible. Keep the index
	// when that config refers to it, otherwise restore the previous index.
	if visible, readErr := readMetadataFile(destination, "config.json", signedSize(maxSparseConfig)); readErr == nil && bytes.Equal(visible, config) {
		return err
	}
	return errors.Join(err, restoreSparseIndex(root, indexPending, indexPath, previous))
}

func restoreSparseIndex(root *os.Root, pending, path string, previous []byte) error {
	if previous == nil {
		return errors.Join(root.Remove(path), syncMirrorDirectory(root, filepath.Dir(path)))
	}
	if err := stageMirrorFile(root, pending, bytes.NewReader(previous), 0o644); err != nil {
		return err
	}
	return renameMirrorPath(root, pending, path)
}
