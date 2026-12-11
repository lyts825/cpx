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
	Kind                      string                         `toml:"kind,omitempty"`
	SourceKind                string                         `toml:"source-kind,omitempty"`
	ArchiveSHA256             string                         `toml:"archive-sha256,omitempty"`
	SourceFiles               []registry.SourceFileReference `toml:"source-files,omitempty"`
	SourceTreeSHA256          string                         `toml:"source-tree-sha256,omitempty"`
	Artifacts                 []registry.ArtifactReference   `toml:"artifacts,omitempty"`
	PortTreeSHA256            string                         `toml:"port-tree-sha256,omitempty"`
	EmbeddedManifestSHA256    string                         `toml:"embedded-manifest-sha256,omitempty"`
	StripComponents           int                            `toml:"strip-components,omitempty"`
	PortArchiveSHA256         string                         `toml:"port-archive-sha256,omitempty"`
	IndexProofSHA256          string                         `toml:"index-proof-sha256,omitempty"`
	PortProofSHA256           string                         `toml:"port-proof-sha256,omitempty"`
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
	Artifacts    []artifactLock    `toml:"artifact,omitempty"`
}

type artifactLock struct {
	Node    string `toml:"node"`
	Variant string `toml:"variant"`
	SHA256  string `toml:"sha256"`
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
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: cpx.lock is absent or empty; run cpx lock")
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&lock); err != nil {
		return nil, fmt.Errorf("LOCK_INVALID: cpx.lock: %w", err)
	}
	if (lock.Format != 1 && lock.Format != lockFormat) || !digestValid(lock.ManifestSHA256) {
		return nil, fmt.Errorf("LOCK_INVALID: cpx.lock has an unsupported format or invalid manifest SHA-256")
	}
	registries := make(map[string]registryLock)
	for _, snapshot := range lock.Registries {
		if _, exists := registries[snapshot.Name]; !model.ValidName(snapshot.Name) || exists || !digestValid(snapshot.SHA256) ||
			snapshot.Kind != "" && snapshot.Kind != registry.SparseKind || snapshot.Signed && snapshot.Kind != registry.SparseKind {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid registry snapshot %q", snapshot.Name)
		}
		registries[snapshot.Name] = snapshot
	}
	packages := make(map[string]packageLock)
	for _, p := range lock.Packages {
		if p.ID == "" || packages[p.ID].ID != "" || p.SourceKind != registry.PrebuiltSourceKind && !digestValid(p.SourceTreeSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid package record %q", p.ID)
		}
		switch p.Kind {
		case directKind:
			if p.SourceKind != "" || p.Artifacts != nil {
				return nil, fmt.Errorf("LOCK_INVALID: direct package %q has prebuilt registry fields", p.ID)
			}
			if err := p.validateDirect(); err != nil {
				return nil, err
			}
		case "":
			if !digestValid(p.PortTreeSHA256) || p.EmbeddedManifestSHA256 != "" || p.StripComponents != 0 || strings.HasPrefix(p.ID, directPrefix) {
				return nil, fmt.Errorf("LOCK_INVALID: invalid registry package record %q", p.ID)
			}
		default:
			return nil, fmt.Errorf("LOCK_INVALID: invalid source kind for package %q", p.ID)
		}
		name, _, _ := strings.Cut(p.ID, "/")
		snapshot := registries[name]
		if snapshot.Signed {
			if !digestValid(p.IndexProofSHA256) || !digestValid(p.PortProofSHA256) {
				return nil, fmt.Errorf("LOCK_INVALID: package %q requires valid index and port proof SHA-256 digests", p.ID)
			}
		} else if p.IndexProofSHA256 != "" || p.PortProofSHA256 != "" {
			return nil, fmt.Errorf("LOCK_INVALID: package %q has signature proofs without a signed sparse registry", p.ID)
		}
		if p.PortArchiveSHA256 != "" && !digestValid(p.PortArchiveSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: invalid port archive SHA-256 for %q", p.ID)
		}
		if snapshot.Kind == registry.SparseKind {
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
		if p.SourceKind == registry.PrebuiltSourceKind && len(p.Artifacts) == 0 {
			return nil, fmt.Errorf("LOCK_INVALID: prebuilt package %q has no artifact pins", p.ID)
		}
		for i, artifact := range p.Artifacts {
			if err := artifact.Validate(); err != nil || i > 0 && p.Artifacts[i-1].Variant >= artifact.Variant {
				return nil, fmt.Errorf("LOCK_INVALID: package %q has an invalid or duplicate prebuilt artifact pin", p.ID)
			}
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
		packages[p.ID] = p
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
	usedArtifacts := make(map[string]map[string]bool)
	for i := range lock.Solutions {
		solution := &lock.Solutions[i]
		if solution.EdgesFrom != nil {
			solution.Edges = lock.Solutions[*solution.EdgesFrom-1].Edges
			solution.EdgesFrom = nil
		}
		if err := validateArtifactSelections(solution, packages); err != nil {
			return nil, err
		}
		for _, selected := range solution.Artifacts {
			id := strings.TrimPrefix(selected.Node, "host:")
			if usedArtifacts[id] == nil {
				usedArtifacts[id] = make(map[string]bool)
			}
			usedArtifacts[id][selected.Variant] = true
		}
	}
	for _, p := range lock.Packages {
		if p.SourceKind == registry.PrebuiltSourceKind && len(p.Artifacts) != len(usedArtifacts[p.ID]) {
			return nil, fmt.Errorf("LOCK_INVALID: package %q has prebuilt artifact pins outside the locked matrix", p.ID)
		}
	}
	return &lock, nil
}

func validateArtifactSelections(solution *solutionLock, packages map[string]packageLock) error {
	if len(solution.Artifacts) == 0 {
		return nil
	}
	nodes := make(map[string]bool, len(solution.Edges))
	for _, edge := range solution.Edges {
		nodes[edge.To] = true
	}
	for i, selection := range solution.Artifacts {
		pkg := packages[strings.TrimPrefix(selection.Node, "host:")]
		if !nodes[selection.Node] || i > 0 && solution.Artifacts[i-1].Node >= selection.Node ||
			!slices.ContainsFunc(pkg.Artifacts, func(pin registry.ArtifactReference) bool {
				return pin.Variant == selection.Variant && pin.SHA256 == selection.SHA256
			}) {
			return fmt.Errorf("LOCK_INVALID: invalid prebuilt selection for %q in %s", selection.Node, solution.Domain)
		}
	}
	return nil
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
		slices.Equal(s.Artifacts, other.Artifacts) &&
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
	return p.PortArchiveSHA256 == version.PortArchiveSHA256 &&
		p.IndexProofSHA256 == version.IndexProofSHA256 && p.PortProofSHA256 == version.PortProofSHA256 &&
		p.matchesTrees(version)
}

func (p packageLock) matchesTrees(version registry.Version) bool {
	return p.PortTreeSHA256 == version.PortTreeSHA256 &&
		p.SourceTreeSHA256 == version.SourceTreeSHA256 &&
		p.ArchiveSHA256 == version.ArchiveSHA256 &&
		(len(p.SourceFiles) > 0) == (version.SourceKind == "files") &&
		(p.SourceKind == registry.PrebuiltSourceKind) == (version.SourceKind == registry.PrebuiltSourceKind)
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
	sourceKind := p.SourceKind
	if len(p.SourceFiles) > 0 {
		sourceKind = "files"
	}
	return registry.Version{
		Name: name, Version: version, Revision: revision, SourceKind: sourceKind,
		ArchiveSHA256: p.ArchiveSHA256, SourceTreeSHA256: p.SourceTreeSHA256,
		PortTreeSHA256: p.PortTreeSHA256, PortArchiveSHA256: p.PortArchiveSHA256,
		IndexProofSHA256: p.IndexProofSHA256, PortProofSHA256: p.PortProofSHA256,
	}, nil
}

func (p packageLock) references() registry.LockPackageReference {
	return registry.LockPackageReference{
		Kind: p.Kind, EmbeddedManifestSHA256: p.EmbeddedManifestSHA256,
		SourceKind: p.SourceKind, Artifacts: p.Artifacts,
		Archive: p.ArchiveSHA256, SourceFiles: p.SourceFiles, Port: p.PortTreeSHA256, Source: p.SourceTreeSHA256,
		PortArchiveSHA256:         p.PortArchiveSHA256,
		IndexProofSHA256:          p.IndexProofSHA256,
		PortProofSHA256:           p.PortProofSHA256,
		EffectiveSourceTreeSHA256: p.EffectiveSourceTreeSHA256, PatchSHA256: p.PatchSHA256, OverlaySHA256: p.OverlaySHA256,
	}
}

func (p packageLock) directPin() registry.DirectPin {
	return registry.DirectPin{
		ArchiveSHA256: p.ArchiveSHA256, SourceTreeSHA256: p.SourceTreeSHA256,
		PortTreeSHA256: p.PortTreeSHA256, ManifestSHA256: p.EmbeddedManifestSHA256,
		StripComponents: p.StripComponents, OverlaySHA256: p.OverlaySHA256,
		PatchedTreeSHA256: p.EffectiveSourceTreeSHA256,
	}
}

func (p packageLock) validateDirect() error {
	identity, hasPrefix := strings.CutPrefix(p.ID, directPrefix)
	coordinate, _, _ := strings.Cut(identity, "/")
	name, tail, hasAt := strings.Cut(coordinate, "@")
	version, revisionText, hasRevision := strings.Cut(tail, "#")
	_, versionErr := semver.StrictNewVersion(version)
	revision, revisionErr := strconv.Atoi(revisionText)
	if !hasPrefix || !hasAt || !hasRevision || !model.ValidName(name) || versionErr != nil ||
		revisionErr != nil || revision <= 0 || p.ID != directID(name, version, revision, p.directPin()) {
		return fmt.Errorf("LOCK_INVALID: invalid direct package identity %q", p.ID)
	}
	if !digestValid(p.ArchiveSHA256) || p.SourceFiles != nil || p.PortArchiveSHA256 != "" ||
		p.StripComponents < 0 || p.StripComponents > 2 {
		return fmt.Errorf("LOCK_INVALID: invalid direct source pins for %q", p.ID)
	}
	if p.PortTreeSHA256 == "" {
		if !digestValid(p.EmbeddedManifestSHA256) || revision != 1 || p.StripComponents > 1 ||
			len(p.PatchSHA256) != 0 || p.OverlaySHA256 != "" || p.EffectiveSourceTreeSHA256 != "" {
			return fmt.Errorf("LOCK_INVALID: invalid embedded manifest pins for %q", p.ID)
		}
	} else if !digestValid(p.PortTreeSHA256) || p.EmbeddedManifestSHA256 != "" {
		return fmt.Errorf("LOCK_INVALID: invalid authored recipe pins for %q", p.ID)
	}
	return nil
}

func fromDirectChoice(c *choice) packageLock {
	pin := c.direct.Pin
	return packageLock{
		ID: c.id, Kind: directKind, ArchiveSHA256: pin.ArchiveSHA256,
		SourceTreeSHA256: pin.SourceTreeSHA256, PortTreeSHA256: pin.PortTreeSHA256,
		EmbeddedManifestSHA256: pin.ManifestSHA256, StripComponents: pin.StripComponents,
		PatchSHA256: append([]string{}, c.manifest.Source.Patches...), OverlaySHA256: pin.OverlaySHA256,
		EffectiveSourceTreeSHA256: pin.PatchedTreeSHA256,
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
	prefixes := make(map[string]bool)
	for _, solution := range f.Solutions {
		for _, edge := range solution.Edges {
			if strings.HasPrefix(strings.TrimPrefix(edge.To, "host:"), prefixSource) {
				prefixes[edge.To] = true
			}
		}
	}
	if len(prefixes) != 0 {
		var sdkReferences registry.LockSolutionReference
		for _, to := range sortedKeys(prefixes) {
			sdkReferences.Edges = append(sdkReferences.Edges, registry.LockEdgeReference{To: to})
		}
		references.Solutions = []registry.LockSolutionReference{sdkReferences}
	}
	return references
}

func fromChoice(c *choice, patches []model.Patch) packageLock {
	p := packageLock{
		ID: c.id, ArchiveSHA256: c.versionRecord.ArchiveSHA256,
		SourceTreeSHA256: c.versionRecord.SourceTreeSHA256, PortTreeSHA256: c.versionRecord.PortTreeSHA256,
		PortArchiveSHA256: c.versionRecord.PortArchiveSHA256,
		IndexProofSHA256:  c.versionRecord.IndexProofSHA256,
		PortProofSHA256:   c.versionRecord.PortProofSHA256,
		PatchSHA256:       append([]string{}, c.manifest.Source.Patches...),
	}
	if c.recipe != nil {
		p.SourceFiles = c.recipe.SourceFiles()
		p.OverlaySHA256 = c.recipe.OverlaySHA256()
	}
	if c.versionRecord.SourceKind == registry.PrebuiltSourceKind {
		p.SourceKind = registry.PrebuiltSourceKind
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
	for key, variant := range state.artifacts {
		locked.Artifacts = append(locked.Artifacts, artifactLock{Node: nodes[key].nodeID(key), Variant: variant.VariantID(), SHA256: variant.SHA256})
	}
	slices.SortFunc(locked.Artifacts, func(a, b artifactLock) int { return strings.Compare(a.Node, b.Node) })
	slices.SortFunc(locked.Edges, func(a, b edgeLock) int {
		return strings.Compare(canonical([]string{a.From, a.Context, a.Name, a.To}), canonical([]string{b.From, b.Context, b.Name, b.To}))
	})
	return locked
}
