package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"cpx/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

const workspaceRecords = "workspace-refs"

type workspaceRecord struct {
	Workspace string              `json:"workspace"`
	Lock      []string            `json:"lock,omitempty"`
	Pending   []string            `json:"pending,omitempty"`
	Mirrors   map[string][]string `json:"mirrors,omitempty"`
}

type LockReferences struct {
	Format         int                     `toml:"format"`
	ManifestSHA256 string                  `toml:"manifest-sha256"`
	Registries     []LockRegistryReference `toml:"registry"`
	Packages       []LockPackageReference  `toml:"package"`
	Solutions      []LockSolutionReference `toml:"solution"`
}

type LockSolutionReference struct {
	Edges []LockEdgeReference `toml:"edge"`
}

type LockEdgeReference struct {
	To string `toml:"to"`
}

type LockRegistryReference struct {
	Name   string `toml:"name"`
	SHA256 string `toml:"snapshot-sha256"`
	Kind   string `toml:"kind,omitempty"`
	Signed bool   `toml:"signed,omitempty"`
}

type LockPackageReference struct {
	Kind                      string                `toml:"kind,omitempty"`
	SourceKind                string                `toml:"source-kind,omitempty"`
	Artifacts                 []ArtifactReference   `toml:"artifacts,omitempty"`
	Archive                   string                `toml:"archive-sha256,omitempty"`
	SourceFiles               []SourceFileReference `toml:"source-files,omitempty"`
	Port                      string                `toml:"port-tree-sha256"`
	PortArchiveSHA256         string                `toml:"port-archive-sha256,omitempty"`
	EmbeddedManifestSHA256    string                `toml:"embedded-manifest-sha256,omitempty"`
	IndexProofSHA256          string                `toml:"index-proof-sha256,omitempty"`
	PortProofSHA256           string                `toml:"port-proof-sha256,omitempty"`
	Source                    string                `toml:"source-tree-sha256"`
	EffectiveSourceTreeSHA256 string                `toml:"effective-source-tree-sha256,omitempty"`
	PatchSHA256               []string              `toml:"patch-sha256,omitempty"`
	OverlaySHA256             string                `toml:"overlay-sha256,omitempty"`
}

// ValidateSourceObjects checks the original input pins before fetching or
// retaining anything from a lock. A recipe pins either one archive or a set
// of raw files in canonical path order.
func (p LockPackageReference) ValidateSourceObjects() error {
	if p.SourceKind == PrebuiltSourceKind {
		if p.Archive != "" || p.SourceFiles != nil || p.Source != "" || len(p.Artifacts) == 0 {
			return fmt.Errorf("a prebuilt-only lock requires artifact pins and cannot contain source inputs")
		}
		return nil
	}
	if p.SourceFiles == nil {
		if !validDigest(p.Archive) {
			return fmt.Errorf("invalid locked archive digest")
		}
		return nil
	}
	if p.Archive != "" || len(p.SourceFiles) == 0 {
		return fmt.Errorf("expected either a locked archive or a nonempty source-files list")
	}
	for i, file := range p.SourceFiles {
		if !portablePath(file.Path) || !validDigest(file.SHA256) || i > 0 && p.SourceFiles[i-1].Path >= file.Path {
			return fmt.Errorf("invalid, duplicate or out-of-order locked source file %q", file.Path)
		}
	}
	return nil
}

func lockObjects(data []byte) ([]string, error) {
	var lock LockReferences
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, err
	}
	return lock.objects()
}

func (lock *LockReferences) objects() ([]string, error) {
	if lock == nil {
		return nil, nil
	}
	if (lock.Format != 1 && lock.Format != 2) || !validDigest(lock.ManifestSHA256) {
		return nil, fmt.Errorf("unsupported lock format or invalid resolution input digest")
	}
	objects := make([]string, 0, len(lock.Registries)+3*len(lock.Packages))
	for _, registry := range lock.Registries {
		if !isRegistryName(registry.Name) || !validDigest(registry.SHA256) {
			return nil, fmt.Errorf("invalid locked snapshot for registry %q", registry.Name)
		}
		switch registry.Kind {
		case "":
			if registry.Signed {
				return nil, fmt.Errorf("invalid signature flag for historical snapshot %q", registry.Name)
			}
			objects = append(objects, snapshotObject(registry.Name, registry.SHA256))
		case "sparse":
			// The lock itself contains the sparse candidates. This identity
			// retains an imported ZIP without pinning a mutable metadata head.
			objects = append(objects, "sparse/"+registry.Name+"/"+registry.SHA256)
			if registry.Signed {
				objects = append(objects, "proofs/"+registry.SHA256)
			}
		default:
			return nil, fmt.Errorf("unknown registry kind %q", registry.Kind)
		}
	}
	for _, p := range lock.Packages {
		embedded := p.Kind == "direct" && p.Port == "" && validDigest(p.EmbeddedManifestSHA256)
		if (!embedded && !validDigest(p.Port)) || (p.SourceKind != PrebuiltSourceKind && !validDigest(p.Source)) {
			return nil, fmt.Errorf("invalid locked package object digest")
		}
		if err := p.ValidateSourceObjects(); err != nil {
			return nil, err
		}
		if p.Source != "" {
			objects = append(objects, "sources/"+p.Source)
		}
		for _, artifact := range p.Artifacts {
			if err := artifact.Validate(); err != nil {
				return nil, err
			}
			objects = append(objects, "archives/"+artifact.SHA256, "prebuilt/"+artifact.TreeSHA256)
			if artifact.ReceiptProofSHA256 != "" {
				objects = append(objects, "proofs/"+artifact.ReceiptProofSHA256)
			}
		}
		if p.Port != "" {
			objects = append(objects, "ports/"+p.Port)
		}
		for _, proof := range []string{p.IndexProofSHA256, p.PortProofSHA256} {
			if proof != "" {
				if !validDigest(proof) {
					return nil, fmt.Errorf("invalid locked signature evidence digest")
				}
				objects = append(objects, "proofs/"+proof)
			}
		}
		if p.PortArchiveSHA256 != "" {
			if !validDigest(p.PortArchiveSHA256) {
				return nil, fmt.Errorf("invalid locked port archive digest")
			}
			objects = append(objects, "port-archives/"+p.PortArchiveSHA256)
		}
		if p.Archive != "" {
			objects = append(objects, "archives/"+p.Archive)
		}
		for _, file := range p.SourceFiles {
			objects = append(objects, "archives/"+file.SHA256)
		}
		if p.EffectiveSourceTreeSHA256 != "" {
			if !validDigest(p.EffectiveSourceTreeSHA256) {
				return nil, fmt.Errorf("invalid locked effective source tree digest")
			}
			objects = append(objects, "sources/"+p.EffectiveSourceTreeSHA256)
		}
		for _, digest := range p.PatchSHA256 {
			if !validDigest(digest) {
				return nil, fmt.Errorf("invalid locked patch digest")
			}
		}
		if p.OverlaySHA256 != "" && (!validDigest(p.OverlaySHA256) || p.EffectiveSourceTreeSHA256 == "") {
			return nil, fmt.Errorf("invalid locked overlay or missing effective source tree digest")
		}
	}
	// Compact locks refer back to earlier inline edge tables. Their SDK
	// identities are already included by scanning each inline edge table.
	for _, solution := range lock.Solutions {
		for _, edge := range solution.Edges {
			id, ok := strings.CutPrefix(strings.TrimPrefix(edge.To, "host:"), "prefix:")
			if !ok {
				continue
			}
			identity, digest, ok := strings.Cut(id, "#")
			if !ok || identity == "" || !validDigest(digest) {
				return nil, fmt.Errorf("invalid SDK prefix lock identity %q", edge.To)
			}
			objects = append(objects, "sdk/"+digest)
		}
	}
	slices.Sort(objects)
	return slices.Compact(objects), nil
}

func snapshotObject(name, digest string) string {
	return "snapshots/" + name + "/" + digest
}

func workspaceRecordName(workspace string) string {
	if runtime.GOOS == "windows" {
		workspace = strings.ToLower(workspace)
	}
	return digestBytes([]byte(workspace)) + ".json"
}

// RegisterWorkspace records a validated on-disk lock and an optional replacement
// before publication. The collector reads the on-disk lock for liveness, so a
// failed publication cannot replace its references.
func (s *Store) RegisterWorkspace(workspace string, verifiedLock, nextLock []byte) error {
	var verified, pending []string
	var err error
	if verifiedLock != nil {
		verified, err = lockObjects(verifiedLock)
		if err != nil {
			return err
		}
	}
	if nextLock != nil {
		pending, err = lockObjects(nextLock)
		if err != nil {
			return err
		}
	}
	return s.registerWorkspace(workspace, verified, pending)
}

// RegisterWorkspaceReferences records lock references from a previously parsed
// lock. A nil lock leaves references to the on-disk lock as they are.
func (s *Store) RegisterWorkspaceReferences(workspace string, verifiedLock, nextLock *LockReferences) error {
	verified, err := verifiedLock.objects()
	if err != nil {
		return err
	}
	pending, err := nextLock.objects()
	if err != nil {
		return err
	}
	return s.registerWorkspace(workspace, verified, pending)
}

func (s *Store) registerWorkspace(workspace string, verified, pending []string) error {
	if !filepath.IsAbs(workspace) {
		return fmt.Errorf("workspace reference must use an absolute path")
	}
	dir := filepath.Join(s.cache, workspaceRecords)
	name := workspaceRecordName(workspace)
	mirror := s.importedMirror()
	record, err := readWorkspaceRecord(dir, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if len(verified)+len(pending) == 0 && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && !record.update(verified, pending, mirror) {
		return nil
	}
	if err := ensureRegistryDirectory(dir); err != nil {
		return err
	}
	release, err := platform.LeaseFile(context.Background(), filepath.Join(dir, name+".lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	record, err = readWorkspaceRecord(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		record = workspaceRecord{Workspace: workspace}
	} else if err != nil {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if !record.update(verified, pending, mirror) {
		return nil
	}
	content, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}

func (r *workspaceRecord) update(verified, pending []string, mirror string) bool {
	changed := verified != nil && !slices.Equal(r.Lock, verified)
	if changed {
		r.Lock = verified
	}
	if !slices.Equal(r.Pending, pending) {
		r.Pending = pending
		changed = true
	}
	if mirror != "" {
		var snapshots []string
		for _, objects := range [][]string{r.Lock, pending} {
			for _, object := range objects {
				if registrySnapshotReference(object) {
					snapshots = append(snapshots, object)
				}
			}
		}
		slices.Sort(snapshots)
		snapshots = slices.Compact(snapshots)
		if len(snapshots) > 0 && !slices.Equal(r.Mirrors[mirror], snapshots) {
			if r.Mirrors == nil {
				r.Mirrors = make(map[string][]string)
			}
			r.Mirrors[mirror] = snapshots
			changed = true
		}
	}
	for digest, snapshots := range r.Mirrors {
		if !slices.ContainsFunc(snapshots, func(snapshot string) bool {
			return slices.Contains(r.Lock, snapshot) || slices.Contains(pending, snapshot)
		}) {
			delete(r.Mirrors, digest)
			changed = true
		}
	}
	return changed
}

func (s *Store) importedMirror() string {
	if s.local == "" {
		return ""
	}
	relative, err := filepath.Rel(filepath.Join(s.cache, "mirrors"), s.local)
	if err != nil || !validDigest(relative) {
		return ""
	}
	return relative
}

func readWorkspaceRecord(dir, name string) (workspaceRecord, error) {
	var record workspaceRecord
	data, err := readRegular(dir, name)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	if !filepath.IsAbs(record.Workspace) || workspaceRecordName(record.Workspace) != name {
		return record, fmt.Errorf("workspace identity differs from record name")
	}
	for _, objects := range [][]string{record.Lock, record.Pending} {
		for _, object := range objects {
			if !validObjectReference(object) || strings.HasPrefix(object, "mirrors/") {
				return record, fmt.Errorf("invalid locked object identity")
			}
		}
	}
	for mirror, snapshots := range record.Mirrors {
		if !validDigest(mirror) {
			return record, fmt.Errorf("invalid mirror identity")
		}
		for _, snapshot := range snapshots {
			if !registrySnapshotReference(snapshot) || !validObjectReference(snapshot) {
				return record, fmt.Errorf("invalid snapshot in mirror reference")
			}
		}
	}
	return record, nil
}

func validObjectReference(key string) bool {
	kind, value, _ := strings.Cut(key, "/")
	switch kind {
	case "snapshots", "sparse":
		name, digest, _ := strings.Cut(value, "/")
		return isRegistryName(name) && validDigest(digest)
	case "archives", "mirrors", "ports", "port-archives", "prebuilt", "proofs", "sdk", "sources":
		return validDigest(value)
	default:
		return false
	}
}

func registrySnapshotReference(key string) bool {
	return strings.HasPrefix(key, "snapshots/") || strings.HasPrefix(key, "sparse/")
}

func writeJSONRecord(dir, name string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	old, err := readRegular(dir, name)
	if err == nil && string(old) == string(content) {
		return nil
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}
