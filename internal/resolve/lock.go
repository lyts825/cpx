package resolve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

const lockFormat = 2

type lockFile struct {
	Format         int            `toml:"format"`
	ManifestSHA256 string         `toml:"manifest-sha256"`
	Registries     []registryLock `toml:"registry,omitempty"`
	Packages       []packageLock  `toml:"package,omitempty"`
	Solutions      []solutionLock `toml:"solution"`
}

type registryLock = registry.LockRegistryReference

type packageLock struct {
	ID                        string                         `toml:"id"`
	ArchiveSHA256             string                         `toml:"archive-sha256,omitempty"`
	SourceFiles               []registry.SourceFileReference `toml:"source-files,omitempty"`
	SourceTreeSHA256          string                         `toml:"source-tree-sha256"`
	PortTreeSHA256            string                         `toml:"port-tree-sha256"`
	PortArchiveSHA256         string                         `toml:"port-archive-sha256,omitempty"`
	PatchSHA256               []string                       `toml:"patch-sha256"`
	OverlaySHA256             string                         `toml:"overlay-sha256,omitempty"`
	EffectiveSourceTreeSHA256 string                         `toml:"effective-source-tree-sha256,omitempty"`
}

type solutionLock struct {
	Domain       string            `toml:"domain"`
	Host         string            `toml:"host"`
	Target       string            `toml:"target"`
	RootFeatures []string          `toml:"root-features"`
	Selector     string            `toml:"selector-sha256"`
	Conditions   map[string]string `toml:"conditions,omitempty"`
	EdgesFrom    *int              `toml:"edges-from,omitempty"`
	Edges        []edgeLock        `toml:"edge,omitempty"`
}

type edgeLock struct {
	From       string   `toml:"from"`
	To         string   `toml:"to"`
	Name       string   `toml:"name"`
	Context    string   `toml:"context"`
	Public     bool     `toml:"public"`
	Features   []string `toml:"features"`
	Components []string `toml:"components,omitempty" json:",omitempty"`
	Request    string   `toml:"request"`
	Override   string   `toml:"override,omitempty"`
}

func parseLock(data []byte) (*lockFile, error) {
	var lock lockFile
	if len(data) == 0 {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: cpx.lock is absent or empty; run cpx build --lock-only")
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&lock); err != nil {
		return nil, fmt.Errorf("LOCK_INVALID: cpx.lock: %w", err)
	}
	if (lock.Format != 1 && lock.Format != lockFormat) || !digestValid(lock.ManifestSHA256) {
		return nil, fmt.Errorf("LOCK_INVALID: cpx.lock has an unsupported format or invalid manifest SHA-256")
	}
	names := make(map[string]string)
	for _, snapshot := range lock.Registries {
		if _, exists := names[snapshot.Name]; !model.ValidName(snapshot.Name) || exists || !digestValid(snapshot.SHA256) ||
			snapshot.Kind != "" && snapshot.Kind != registry.SparseKind {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid registry snapshot %q", snapshot.Name)
		}
		names[snapshot.Name] = snapshot.Kind
	}
	packages := make(map[string]bool)
	for _, p := range lock.Packages {
		if p.ID == "" || packages[p.ID] || !digestValid(p.PortTreeSHA256) || !digestValid(p.SourceTreeSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid package record %q", p.ID)
		}
		if p.PortArchiveSHA256 != "" && !digestValid(p.PortArchiveSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: invalid port archive SHA-256 for %q", p.ID)
		}
		if name, _, _ := strings.Cut(p.ID, "/"); names[name] == registry.SparseKind {
			if p.PortArchiveSHA256 == "" {
				return nil, fmt.Errorf("LOCK_INVALID: sparse package %q lacks a port archive SHA-256", p.ID)
			}
			if _, err := p.version(name); err != nil {
				return nil, err
			}
		}
		if err := p.references().ValidateSourceObjects(); err != nil {
			return nil, fmt.Errorf("LOCK_INVALID: package %q: %w", p.ID, err)
		}
		for _, digest := range p.PatchSHA256 {
			if !digestValid(digest) {
				return nil, fmt.Errorf("LOCK_INVALID: invalid patch SHA-256 for %q", p.ID)
			}
		}
		if p.OverlaySHA256 != "" && !digestValid(p.OverlaySHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: invalid overlay SHA-256 for %q", p.ID)
		}
		edited := p.OverlaySHA256 != "" || len(p.PatchSHA256) != 0
		if !edited && p.EffectiveSourceTreeSHA256 != "" || edited && !digestValid(p.EffectiveSourceTreeSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: effective source tree SHA-256 for %q must accompany its overlay or patch hashes", p.ID)
		}
		packages[p.ID] = true
	}
	solutions := make(map[string]bool)
	for i, solution := range lock.Solutions {
		key := canonical([]string{solution.Domain, solution.Host, solution.Target, solution.Selector})
		if solution.Domain == "" || solution.Host == "" || solution.Target == "" || !digestValid(solution.Selector) || solutions[key] {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid solution for %s host=%s target=%s", solution.Domain, solution.Host, solution.Target)
		}
		solutions[key] = true
		for _, edge := range solution.Edges {
			if err := model.ValidateComponents(edge.Components); err != nil {
				return nil, fmt.Errorf("LOCK_INVALID: solution %d edge %s -> %s: %w", i+1, edge.From, edge.To, err)
			}
		}
		if solution.EdgesFrom == nil {
			continue
		}
		if lock.Format == 1 {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d uses edges-from in lock format 1", i+1)
		}
		ref := *solution.EdgesFrom
		if solution.Edges != nil {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d has both edges-from and inline edges", i+1)
		}
		if ref < 1 || ref > i {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d edges-from %d must refer to an earlier solution", i+1, ref)
		}
		anchor := lock.Solutions[ref-1]
		if anchor.EdgesFrom != nil || len(anchor.Edges) == 0 {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d edges-from %d must refer to nonempty inline edges", i+1, ref)
		}
	}
	// Expand only after checking every original reference for chains.
	for i := range lock.Solutions {
		solution := &lock.Solutions[i]
		if solution.EdgesFrom != nil {
			solution.Edges = lock.Solutions[*solution.EdgesFrom-1].Edges
			solution.EdgesFrom = nil
		}
	}
	return &lock, nil
}

func marshalLock(lock *lockFile) ([]byte, error) {
	document := *lock
	document.Solutions = slices.Clone(lock.Solutions)
	firstByEdges := make(map[string]int)
	for i := range document.Solutions {
		solution := &document.Solutions[i]
		if len(solution.Edges) == 0 {
			continue
		}
		key := canonical(solution.Edges)
		if ref, exists := firstByEdges[key]; exists {
			solution.EdgesFrom = &ref
			solution.Edges = nil
		} else {
			firstByEdges[key] = i + 1
		}
	}
	return toml.Marshal(document)
}

func (s solutionLock) equal(other solutionLock) bool {
	return s.Domain == other.Domain && s.Host == other.Host && s.Target == other.Target && s.Selector == other.Selector &&
		slices.Equal(s.RootFeatures, other.RootFeatures) && maps.Equal(s.Conditions, other.Conditions) &&
		slices.EqualFunc(s.Edges, other.Edges, func(a, b edgeLock) bool {
			return a.From == b.From && a.To == b.To && a.Name == b.Name && a.Context == b.Context &&
				a.Public == b.Public && a.Request == b.Request && a.Override == b.Override &&
				slices.Equal(a.Features, b.Features) && slices.Equal(a.Components, b.Components)
		})
}

func digestValid(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (f *lockFile) matching(j job) *solutionLock {
	if f == nil {
		return nil
	}
	for i := range f.Solutions {
		entry := &f.Solutions[i]
		if entry.Domain == j.domain && entry.Host == j.row.Host && entry.Target == j.row.Target && entry.Selector == selector(j) {
			return entry
		}
	}
	return nil
}

func (f *lockFile) pkg(id string) *packageLock {
	for i := range f.Packages {
		if f.Packages[i].ID == id {
			return &f.Packages[i]
		}
	}
	return nil
}

func (f *lockFile) snapshot(name string) *registryLock {
	for i := range f.Registries {
		snapshot := &f.Registries[i]
		if snapshot.Name == name {
			return snapshot
		}
	}
	return nil
}

func selector(j job) string {
	digest := sha256.Sum256([]byte(canonical(j.row)))
	return hex.EncodeToString(digest[:])
}

func (p packageLock) matches(version registry.Version) bool {
	return p.PortArchiveSHA256 == version.PortArchiveSHA256 && p.matchesTrees(version)
}

func (p packageLock) matchesTrees(version registry.Version) bool {
	return p.PortTreeSHA256 == version.PortTreeSHA256 &&
		p.SourceTreeSHA256 == version.SourceTreeSHA256 &&
		p.ArchiveSHA256 == version.ArchiveSHA256 &&
		(len(p.SourceFiles) > 0) == (version.SourceKind == "files")
}

func (p packageLock) version(registryName string) (registry.Version, error) {
	packageID, prefixOK := strings.CutPrefix(p.ID, registryName+"/")
	name, tail, atOK := strings.Cut(packageID, "@")
	version, revisionText, hashOK := strings.Cut(tail, "#")
	_, versionErr := semver.StrictNewVersion(version)
	revision, revisionErr := strconv.Atoi(revisionText)
	if !prefixOK || !atOK || !hashOK || !model.ValidName(name) || versionErr != nil ||
		revisionErr != nil || revision <= 0 || strconv.Itoa(revision) != revisionText {
		return registry.Version{}, fmt.Errorf("LOCK_INVALID: invalid sparse package identity %q", p.ID)
	}
	sourceKind := ""
	if len(p.SourceFiles) > 0 {
		sourceKind = "files"
	}
	return registry.Version{
		Name: name, Version: version, Revision: revision, SourceKind: sourceKind,
		ArchiveSHA256: p.ArchiveSHA256, SourceTreeSHA256: p.SourceTreeSHA256,
		PortTreeSHA256: p.PortTreeSHA256, PortArchiveSHA256: p.PortArchiveSHA256,
	}, nil
}

func (p packageLock) references() registry.LockPackageReference {
	return registry.LockPackageReference{
		Archive: p.ArchiveSHA256, SourceFiles: p.SourceFiles, Port: p.PortTreeSHA256, Source: p.SourceTreeSHA256,
		PortArchiveSHA256:         p.PortArchiveSHA256,
		EffectiveSourceTreeSHA256: p.EffectiveSourceTreeSHA256, PatchSHA256: p.PatchSHA256, OverlaySHA256: p.OverlaySHA256,
	}
}

func (f *lockFile) references() *registry.LockReferences {
	if f == nil {
		return nil
	}
	references := &registry.LockReferences{Format: f.Format, ManifestSHA256: f.ManifestSHA256, Registries: f.Registries}
	for _, p := range f.Packages {
		references.Packages = append(references.Packages, p.references())
	}
	return references
}

func fromChoice(c *choice, patches []model.Patch) packageLock {
	p := packageLock{
		ID: c.id, ArchiveSHA256: c.versionRecord.ArchiveSHA256,
		SourceTreeSHA256: c.versionRecord.SourceTreeSHA256, PortTreeSHA256: c.versionRecord.PortTreeSHA256,
		PortArchiveSHA256: c.versionRecord.PortArchiveSHA256,
		PatchSHA256:       append([]string{}, c.manifest.Source.Patches...),
	}
	if c.recipe != nil {
		p.SourceFiles = c.recipe.SourceFiles()
		p.OverlaySHA256 = c.recipe.OverlaySHA256()
	}
	for _, patch := range patches {
		p.PatchSHA256 = append(p.PatchSHA256, patch.SHA256)
	}
	return p
}

func (s *solutionLock) preferences() map[packageKey]string {
	preferred := make(map[packageKey]string)
	if s == nil {
		return preferred
	}
	for _, edge := range s.Edges {
		if edge.Name != "" {
			preferred[packageKey{edge.Context, edge.Name}] = strings.TrimPrefix(edge.To, "host:")
		}
	}
	return preferred
}

func lockedSolution(j job, nodes map[packageKey]*choice, state *solutionState) solutionLock {
	locked := solutionLock{
		Domain: j.domain, Host: j.row.Host, Target: j.row.Target, Selector: selector(j),
		Conditions: j.row.Conditions, RootFeatures: state.features[state.root],
	}
	for _, parent := range orderedPackages(state.edges) {
		from := nodes[parent].nodeID(parent)
		for _, edge := range state.edges[parent] {
			locked.Edges = append(locked.Edges, edgeLock{
				From: from, To: nodes[edge.child].nodeID(edge.child), Name: edge.alias,
				Context: edge.child.context, Public: edge.public, Features: edge.features, Components: edge.components,
				Request: edge.original, Override: edge.override,
			})
		}
	}
	slices.SortFunc(locked.Edges, func(a, b edgeLock) int {
		return strings.Compare(canonical([]string{a.From, a.Context, a.Name, a.To}), canonical([]string{b.From, b.Context, b.Name, b.To}))
	})
	return locked
}
