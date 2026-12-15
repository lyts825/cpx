// Package registry loads and verifies content-addressed registry objects.
package registry

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"cpx/internal/model"
	"cpx/internal/platform"
)

type Store struct {
	cache           string
	local           string
	ctx             context.Context
	config          Config
	revocations     model.Revocations
	policy          FetchPolicy
	transport       ObjectTransport
	metadataMu      sync.Mutex
	sparseSnapshots map[string]*Snapshot
	seed            func() (*Store, error)
}

type Snapshot struct {
	Name   string
	SHA256 string
	Kind   string
	Signed bool

	store       *Store
	versions    map[string][]Version
	summaries   map[string]map[string]CatalogSummary
	versionsMu  sync.Mutex
	sparse      *sparseConfigDocument
	sparseLocal bool
	signatures  SignaturePolicy
}

type Version struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	Revision          int    `json:"revision"`
	ArchiveSHA256     string `json:"archive-sha256,omitempty"`
	SourceKind        string `json:"source-kind,omitempty"`
	SourceTreeSHA256  string `json:"source-tree-sha256,omitempty"`
	PortTreeSHA256    string `json:"port-tree-sha256"`
	PortArchiveSHA256 string `json:"port-archive-sha256,omitempty"`
	PortProofSHA256   string `json:"port-proof-sha256,omitempty"`
	IndexProofSHA256  string `json:"-"`
	Yanked            bool   `json:"yanked,omitempty"`
}

type Recipe struct {
	Port    *model.Manifest
	Version Version

	snapshot       *Snapshot
	version        Version
	strip          int
	plainTar       bool
	includeFiles   []string
	sourceFiles    []SourceFileReference
	sourceURLs     []string
	sourceFileURLs map[string][]string
	artifacts      []model.PrebuiltArtifact
	patches        []string
	patchedTree    string
	overlay        tree
	overlaySHA256  string
}

// Open loads a local registry. Callers sharing the cache with the collector
// must hold the platform cache lease through use of the resulting objects.
func Open(cacheDir, registryDir string) (*Store, error) {
	if cacheDir == "" {
		return nil, fmt.Errorf("registry cache directory is required")
	}
	cache, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	policy, err := model.LoadRevocations()
	if err != nil {
		return nil, err
	}
	store := &Store{cache: filepath.Join(cache, "registry"), ctx: context.Background(), revocations: policy}
	if err := store.initializeLegacy(); err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: initialize registry inventory: %w", err)
	}
	if registryDir != "" {
		store.local, err = filepath.Abs(registryDir)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(store.local)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: offline registry input %s: %w", store.local, err)
		}
		if err != nil {
			return nil, fmt.Errorf("offline registry input %s: %w", store.local, err)
		}
		if !info.IsDir() && strings.EqualFold(filepath.Ext(store.local), ".zip") {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: offline registry ZIP %s is not a regular file", store.local)
			}
			store.local, err = openMirrorZIP(store.cache, store.local)
			if err != nil {
				return nil, err
			}
		}
		root, err := os.OpenRoot(store.local)
		if err != nil {
			return nil, fmt.Errorf("offline registry directory %s: %w", store.local, err)
		}
		root.Close()
	}
	return store, nil
}

func isRegistryName(name string) bool {
	return model.ValidName(name) && safeComponent(name)
}

func (s *Store) Names() ([]string, error) {
	names := make(map[string]bool)
	if s.seed != nil {
		names[officialRegistryName] = true
	}
	for name := range s.config.Registries {
		names[name] = true
	}
	current := filepath.Join(s.cache, "current")
	entries, err := os.ReadDir(current)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		name, reference := strings.CutSuffix(entry.Name(), ".ref")
		if reference && entry.Type().IsRegular() && isRegistryName(name) {
			names[name] = true
		}
	}
	local, err := s.localRegistryNames()
	if err != nil {
		return nil, err
	}
	for name := range local {
		names[name] = true
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

// PreferredRegistry selects a source for an unqualified package name.
// A single explicitly supplied mirror takes precedence over user and built-in defaults.
func (s *Store) PreferredRegistry() (string, error) {
	local, err := s.localRegistryNames()
	if err != nil {
		return "", err
	}
	if len(local) == 1 {
		for name := range local {
			return name, nil
		}
	}
	return cmp.Or(s.config.defaultRegistry, s.config.builtInRegistry), nil
}

// DefaultSource resolves an unqualified dependency, including the legacy
// single-registry and "default" fallbacks when there is no preference.
func (s *Store) DefaultSource() (string, error) {
	if name, err := s.PreferredRegistry(); name != "" || err != nil {
		return name, err
	}
	names, err := s.Names()
	if err != nil {
		return "", err
	}
	if len(names) == 1 {
		return names[0], nil
	}
	if slices.Contains(names, "default") {
		return "default", nil
	}
	if len(names) == 0 {
		return "", fmt.Errorf("OFFLINE_OBJECT_MISSING: no local registry is available; set --registry-dir")
	}
	return "", fmt.Errorf("SOURCE_CONFLICT: choose an explicit registry from %s", strings.Join(names, ", "))
}

func (s *Store) localRegistryNames() (map[string]bool, error) {
	if s.local == "" {
		return nil, nil
	}
	names := make(map[string]bool)
	config, _, err := s.readLocalSparseConfig()
	if err != nil {
		return nil, err
	}
	if config != nil {
		names[config.Name] = true
	}
	entries, err := os.ReadDir(filepath.Join(s.local, "registries"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isRegistryName(entry.Name()) {
			continue
		}
		index, err := openRegular(s.local, filepath.Join("registries", entry.Name(), "index.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		index.Close()
		names[entry.Name()] = true
	}
	return names, nil
}

// Snapshot loads a current registry snapshot or the exact historical offline
// index digest. Use LockedSparseSnapshot to replay a sparse lock.
func (s *Store) Snapshot(name, expected string) (*Snapshot, error) {
	if name == officialRegistryName && s.seed != nil && expected == "" {
		seed, err := s.seed()
		if err != nil {
			return nil, err
		}
		return seed.Snapshot(name, expected)
	}
	if !isRegistryName(name) || expected != "" && !validDigest(expected) {
		return nil, fmt.Errorf("invalid registry snapshot identity %q SHA-256 %q", name, expected)
	}
	if expected != "" {
		cached, err := s.cachedSnapshot(name, expected)
		if cached != nil || err != nil {
			return cached, err
		}
	}
	if s.local != "" {
		current := filepath.Join("registries", name, "index.json")
		if expected == "" {
			if snapshot, err := s.signedMirrorSnapshot(name); snapshot != nil || err != nil {
				return snapshot, err
			}
		}
		if expected != "" {
			history := filepath.Join("registries", name, "snapshots", expected+".json")
			data, err := readRegular(s.local, history)
			switch {
			case err == nil:
				return s.importSnapshot(name, expected, data, false)
			case !errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s snapshot %s: %w", name, expected, err)
			}
		}
		data, err := readRegular(s.local, current)
		switch {
		case err == nil && (expected == "" || digestBytes(data) == expected):
			return s.importSnapshot(name, expected, data, true)
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s current snapshot: %w", name, err)
		}
	}
	if expected == "" {
		if snapshot, err := s.sparseSnapshot(name); snapshot != nil || err != nil {
			return snapshot, err
		}
		return s.currentSnapshot(name)
	}
	return nil, s.missing("registry "+name, "index snapshot", expected)
}

func (s *Store) snapshotPath(name, digest string) string {
	return filepath.Join(s.cache, "snapshots", name, digest)
}

func (s *Store) cachedSnapshot(name, expected string) (*Snapshot, error) {
	var snapshot *Snapshot
	_, err := verifyObject(s.snapshotPath(name, expected), func(dir string) error {
		data, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		snapshot, err = s.parseSnapshot(name, expected, data)
		return err
	})
	return snapshot, err
}

func (s *Store) currentSnapshot(name string) (*Snapshot, error) {
	data, err := readRegular(filepath.Join(s.cache, "current"), name+".ref")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, s.missing("registry "+name, "current index snapshot", "")
	}
	if err != nil {
		return nil, err
	}
	digest := strings.TrimSpace(string(data))
	if !validDigest(digest) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid cached reference for registry %s", name)
	}
	snapshot, err := s.cachedSnapshot(name, digest)
	if snapshot == nil && err == nil {
		return nil, s.missing("registry "+name, "index snapshot", digest)
	}
	return snapshot, err
}

func (s *Store) importSnapshot(name, expected string, data []byte, current bool) (*Snapshot, error) {
	if expected == "" {
		expected = digestBytes(data)
	}
	verify := func(dir string) error {
		cached, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		_, err = s.parseSnapshot(name, expected, cached)
		return err
	}
	snapshot, err := s.parseSnapshot(name, expected, data)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s index %s: %w", name, expected, err)
	}
	if err := publishObject(s.snapshotPath(name, expected), verify, func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "index.json"), data, 0o644)
	}); err != nil {
		return nil, err
	}
	if current {
		if err := writeReference(filepath.Join(s.cache, "current", name+".ref"), []byte(expected+"\n")); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

func (s *Store) parseSnapshot(name, expected string, data []byte) (*Snapshot, error) {
	if s.config.TrustFor(name).Required {
		return nil, fmt.Errorf("required Ed25519 signatures are unavailable in the legacy index for %q", name)
	}
	if digest := digestBytes(data); digest != expected {
		return nil, fmt.Errorf("index SHA-256 mismatch for %s: expected %s, got %s", name, expected, digest)
	}
	var raw indexDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF || raw.Format != 1 || raw.Name != name || raw.Versions == nil {
		return nil, fmt.Errorf("unexpected index format or registry name for %q", name)
	}
	versions, err := parseIndexVersions(name, "", raw.Versions, false)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Name: name, SHA256: expected, store: s, versions: versions}, nil
}

func (v Version) id(registry string) string {
	return fmt.Sprintf("%s/%s@%s#%d", registry, v.Name, v.Version, v.Revision)
}

func (s *Store) missing(owner, kind, digest string) error {
	if digest != "" {
		kind += " SHA-256 " + digest
	}
	if s.local == "" {
		return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s", owner, kind, s.cache)
	}
	return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s and %s", owner, kind, s.local, s.cache)
}

func (s *Snapshot) Versions(name string) []Version {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	return append([]Version(nil), s.versions[name]...)
}

func (s *Snapshot) Recipe(version Version) (*Recipe, error) {
	id := version.id(s.Name)
	if s.store != nil {
		if err := s.store.revocations.Check(id); err != nil {
			return nil, err
		}
	}
	found := false
	for _, candidate := range s.Versions(version.Name) {
		if candidate == version {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s does not match snapshot %s", id, s.SHA256)
	}
	if err := s.verifyPortSignature(version); err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	var port *model.Manifest
	var overlay tree
	var overlaySHA256 string
	verify := func(dir string) error {
		var err error
		port, overlay, overlaySHA256, err = readPortTree(dir, version)
		return err
	}
	dest := filepath.Join(s.store.cache, "ports", version.PortTreeSHA256)
	exists, err := verifyObject(dest, verify)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	if !exists {
		err := publishWithCleanupContext(s.store.ctx, dest, verify, func(stage string) error {
			return s.importPort(version, stage)
		}, platform.RemoveAll)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
	}
	fileURLs := make(map[string][]string, len(port.Source.Files))
	for _, file := range port.Source.Files {
		fileURLs[file.SHA256] = append(fileURLs[file.SHA256], file.URLs...)
	}
	artifacts := slices.Clone(port.Artifacts)
	for i := range artifacts {
		artifacts[i].When = maps.Clone(artifacts[i].When)
		artifacts[i].URLs = slices.Clone(artifacts[i].URLs)
	}
	return &Recipe{Port: port, Version: version, snapshot: s, version: version,
		strip: port.Source.StripComponents, includeFiles: slices.Clone(port.Source.IncludeFiles), sourceFiles: sourceFileReferences(port.Source),
		sourceURLs: slices.Clone(port.Source.URLs), sourceFileURLs: fileURLs, artifacts: artifacts,
		patches: slices.Clone(port.Source.Patches), patchedTree: port.Source.PatchedTreeSHA256,
		overlay: overlay, overlaySHA256: overlaySHA256}, nil
}

func readPort(dir string, version Version) (*model.Manifest, error) {
	port, _, _, err := readPortTree(dir, version)
	return port, err
}

func readPortTree(dir string, version Version) (*model.Manifest, tree, string, error) {
	const manifestName = "port.toml"
	var data []byte
	entries, err := scanTreeReading(dir, false, false, manifestName, &data)
	if err != nil {
		return nil, nil, "", err
	}
	if actual := treeDigest(entries); actual != version.PortTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe tree SHA-256 mismatch: expected %s, got %s", version.PortTreeSHA256, actual)
	}
	if entries[manifestName].Kind != fileEntry {
		return nil, nil, "", fmt.Errorf("recipe has no regular %s", manifestName)
	}
	port, err := model.ParsePort(data)
	if err != nil {
		return nil, nil, "", err
	}
	kind := version.SourceKind
	if kind == "" {
		kind = "archive"
	}
	if kind == PrebuiltSourceKind && port.Build.Driver == "prebuilt" && port.Source.Kind == "" {
		kind = ""
	}
	if port.Port.Name != version.Name || port.Port.Version != version.Version || port.Port.Revision != version.Revision ||
		port.Source.Kind != kind || port.Source.SHA256 != version.ArchiveSHA256 || port.Source.TreeSHA256 != version.SourceTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe identity or source digests differ from the index")
	}
	if kind == "files" {
		if actual := sourceFileTreeDigest(port.Source.Files); actual != version.SourceTreeSHA256 {
			return nil, nil, "", fmt.Errorf("source.files tree SHA-256 mismatch: expected %s, got %s", version.SourceTreeSHA256, actual)
		}
	}
	overlay, overlaySHA256, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches))
	return port, overlay, overlaySHA256, err
}

func (s *Snapshot) Materialize(recipe *Recipe) (string, error) {
	return s.MaterializeForBuild(recipe, nil)
}

// MaterializeForBuild registers the release of Windows handles that prevent
// verified sources from being removed while the build is using them.
func (s *Snapshot) MaterializeForBuild(recipe *Recipe, hold func(func() error)) (string, error) {
	if recipe == nil || recipe.snapshot != s || recipe.version != recipe.Version {
		return "", fmt.Errorf("recipe does not belong to registry snapshot %s", s.SHA256)
	}
	verified, err := s.Recipe(recipe.version)
	if err != nil {
		return "", err
	}
	return s.MaterializeResolved(verified, hold)
}

// MaterializeResolved uses a recipe authenticated earlier in this resolution.
// The caller must open a fresh store and read the recipe for every invocation.
func (s *Snapshot) MaterializeResolved(recipe *Recipe, hold func(func() error)) (string, error) {
	dir, _, err := s.MaterializePatched(recipe, "", nil, "", hold)
	return dir, err
}

func (s *Snapshot) materializeBase(recipe *Recipe, hold func(func() error)) (string, error) {
	version := recipe.version
	id := version.id(s.Name)
	inputs, err := s.sourceInputs(recipe)
	if err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	return s.store.cacheSource(id, version.SourceTreeSHA256, hold, func(stage string) error {
		return inputs.materialize(context.Background(), stage, recipe.strip, recipe.includeFiles, version.ArchiveSHA256, version.SourceTreeSHA256)
	})
}

func (s *Snapshot) sourceInputs(recipe *Recipe) (sourceInputs, error) {
	id := recipe.version.id(s.Name)
	if recipe.version.SourceKind != "files" {
		archive, err := s.store.sourceObjectFrom(s.Name, id, recipe.version.ArchiveSHA256, false, recipe.sourceURLs)
		return sourceInputs{archive: archive, plainTar: recipe.plainTar}, err
	}
	var inputs sourceInputs
	objects := make(map[string]string)
	for _, file := range recipe.sourceFiles {
		blob, exists := objects[file.SHA256]
		if !exists {
			var err error
			blob, err = s.store.sourceObjectFrom(s.Name, id+" source file "+file.Path, file.SHA256, true, recipe.sourceFileURLs[file.SHA256])
			if err != nil {
				return sourceInputs{}, err
			}
			objects[file.SHA256] = blob
		}
		inputs.files = append(inputs.files, sourceFileInput{SourceFileReference: file, root: filepath.Dir(blob), name: filepath.Base(blob)})
	}
	return inputs, nil
}

func (s *Store) cacheSource(id, digest string, hold func(func() error), populate func(string) error) (string, error) {
	// Older cached materializations had writable entries. Populate a sealed
	// generation from the verified archive without modifying those objects.
	return s.cacheVerifiedTree(id, digest, s.sourcePaths(digest), hold, populate)
}

func (s *Store) cacheVerifiedTree(id, digest string, paths []string, hold func(func() error), populate func(string) error) (string, error) {
	dest := paths[0]
	var pins *sourcePins
	if hold != nil && runtime.GOOS == "windows" {
		pins = new(sourcePins)
	}
	retained := false
	defer func() {
		if !retained {
			_ = pins.close()
		}
	}()
	verifiedPath := func(dir string) string {
		if pins != nil {
			hold(pins.close)
			retained = true
		}
		return filepath.Join(dir, "tree")
	}
	verify := func(dir string) error { return verifyPinnedSource(dir, digest, pins) }
	for _, cached := range paths {
		if exists, err := verifyObject(cached, verify); exists || err != nil {
			if err != nil {
				return "", fmt.Errorf("%s: %w", id, err)
			}
			return verifiedPath(cached), nil
		}
	}
	verifyPublication := func(dir string) error {
		if dir == dest {
			return verify(dir)
		}
		return verifySource(dir, digest)
	}
	if err := publishWithCleanupContext(s.ctx, dest, verifyPublication, func(stage string) error {
		if err := populate(stage); err != nil {
			return err
		}
		return sealSource(stage)
	}, removeSourceObject); err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	if pins != nil && len(pins.files) == 0 {
		// The stage needs to remain renameable until it has been published.
		// Verify the published object with deletion excluded before returning
		// its path to the compiler.
		if err := verify(dest); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", id, err)
		}
	}
	return verifiedPath(dest), nil
}

func (s *Store) sourcePath(digest string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(s.cache, "sources", "windows-readonly-v2", digest)
	}
	return filepath.Join(s.cache, "sources", runtime.GOOS+"-readonly-v1", digest)
}

func (s *Store) sourcePaths(digest string) []string {
	paths := []string{s.sourcePath(digest)}
	if runtime.GOOS == "windows" {
		paths = append(paths, filepath.Join(s.cache, "sources", "windows-readonly-v1", digest))
	}
	return paths
}

// RemoveSource removes a sealed source object by digest. A cache collector
// calls it while holding the cache exclusively and after checking references.
func (s *Store) RemoveSource(digest string) error {
	if !validDigest(digest) {
		return fmt.Errorf("invalid source tree SHA-256 %q", digest)
	}
	if err := requireSourceDirectory(filepath.Join(s.cache, "sources")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, dir := range s.sourcePaths(digest) {
		if err := requireSourceDirectory(filepath.Dir(dir)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := removeSourceObject(dir); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) archive(owner, digest string) (string, error) {
	return s.sourceObject(owner, digest, false)
}

func (s *Store) sourceObject(owner, digest string, raw bool) (string, error) {
	return s.sourceObjectFrom("", owner, digest, raw, nil)
}

func (s *Store) sourceObjectFrom(registry, owner, digest string, raw bool, upstream []string) (string, error) {
	if !validDigest(digest) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid source SHA-256 %q", digest)
	}
	kind := "source archive"
	suffixes := append([]string{""}, sourceArchiveSuffixes...)
	if raw {
		kind = "source file"
		suffixes = []string{""}
	}
	dest := filepath.Join(s.cache, "archives", digest)
	verify := func(dir string) error {
		file, err := openRegular(dir, "archive")
		if err != nil {
			return err
		}
		defer file.Close()
		actual, _, err := hashSourceObject(file, raw)
		if err != nil {
			return err
		}
		if actual != digest {
			return fmt.Errorf("%s SHA-256 mismatch: expected %s, got %s", kind, digest, actual)
		}
		return nil
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return filepath.Join(dest, "archive"), err
	}
	maxBytes := int64(maxSourceArchiveInput)
	if raw {
		maxBytes = maxSourceArchiveFile
	}
	localPaths := make([]string, 0, len(suffixes)+1)
	for _, ext := range suffixes {
		localPaths = append(localPaths, filepath.Join("archives", digest+ext))
	}
	remotePath := sparseArchivePath(digest)
	localPaths = append(localPaths, remotePath)
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(registry, "archives", owner, kind, digest, remotePath, localPaths, upstream, maxBytes, raw, filepath.Join(stage, "archive"))
	}, platform.RemoveAll)
	return filepath.Join(dest, "archive"), err
}
