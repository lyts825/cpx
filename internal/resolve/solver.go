package resolve

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
	"github.com/Masterminds/semver/v3"
)

type packageKey struct {
	context string
	name    string
}

type choice struct {
	rank          int
	id            string
	source        string
	version       string
	local         *localPackage
	direct        *registry.DirectPackage
	snapshot      *registry.Snapshot
	versionRecord registry.Version
	recipe        *registry.Recipe
	prefix        *model.PrebuiltPackage
	manifest      *model.Manifest
}

func (c *choice) nodeID(key packageKey) string {
	if key.context == "host" {
		return "host:" + c.id
	}
	return c.id
}

type requirement struct {
	parent           packageKey
	child            packageKey
	alias            string
	source           string
	original         string
	version          string
	features         []string
	components       []string
	public           bool
	dev              bool
	buildOnly        bool
	override         string
	path             string
	featureDependent bool
}

type pairing struct {
	parent       packageKey
	host, target packageKey
	path         string
}

type solutionState struct {
	root         packageKey
	requirements map[packageKey][]requirement
	edges        map[packageKey][]requirement
	features     map[packageKey][]string
	targets      map[packageKey]map[string]bool
	artifacts    map[packageKey]*model.PrebuiltArtifact
	prebuilt     map[packageKey]*model.PrebuiltPackage
	paths        map[packageKey]string
	pairs        []pairing
}

type solver struct {
	workspace       *workspace
	store           *registry.Store
	job             job
	snapshots       map[string]*registry.Snapshot
	recipes         map[string]*registry.Recipe
	directs         map[string]*registry.DirectPackage
	directRequests  map[string]registry.DirectRequest
	constraints     map[string]*semver.Constraints
	versions        map[string]*semver.Version
	pinned          *lockFile
	previous        *lockFile
	preferred       map[packageKey]string
	upgradePackages map[string]bool
	catalogs        map[packageKey]*candidateCatalog
	staticRules     map[dependencyRule]bool
	defaultRegistry string
	metrics         solveMetrics
}

type unavailableMetadata struct{ error }

func (e unavailableMetadata) Unwrap() error { return e.error }

type graphConflict struct {
	key packageKey
	err error
}

func (e graphConflict) Error() string { return e.err.Error() }

func (s *solver) solve() (map[packageKey]*choice, *solutionState, error) {
	root := packageKey{"target", s.job.root.manifest.Package.Name}
	// An executable-only project cannot provide a library. Keep its workspace
	// identity distinct from a same-named dependency (e.g. app -> cpx/app).
	// Library providers still share one key per name and context.
	if !slices.ContainsFunc(s.job.root.manifest.Targets, func(t model.Target) bool {
		return model.LibraryTarget(t.Kind)
	}) {
		root.name = s.job.root.id
	}
	s.constraints = make(map[string]*semver.Constraints)
	s.versions = make(map[string]*semver.Version)
	s.catalogs = make(map[packageKey]*candidateCatalog)
	s.directRequests = make(map[string]registry.DirectRequest)
	s.staticRules = make(map[dependencyRule]bool)
	initial := &choice{id: s.job.root.id, source: s.job.root.dir, version: s.job.root.manifest.Package.Version,
		local: s.job.root, manifest: s.job.root.manifest}
	s.catalog(root).add(initial.source, []*choice{initial})
	p := newPubgrub()
	p.assign(versionTerm{root, exactVersion(initial.rank), true}, nil, initial)
	nodes, state, err := s.solveGraph(p, root)
	s.metrics = p.metrics
	if err != nil {
		return nil, nil, fmt.Errorf("%s (host=%s target=%s): %w", s.job.domain, s.job.row.Host, s.job.row.Target, err)
	}
	return nodes, state, nil
}

func (s *solver) solveGraph(p *pubgrub, root packageKey) (map[packageKey]*choice, *solutionState, error) {
	for {
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}

		state, err := s.derive(p.selected, root)
		var branch graphConflict
		if err != nil && !errors.As(err, &branch) {
			return nil, nil, err
		}
		if err := s.addRequirements(p, state); err != nil {
			return nil, nil, err
		}
		if branch.err != nil {
			p.add(&incompatibility{terms: introduction(state, p.selected, branch.key, true), err: branch.err})
			continue
		}
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}
		keys := orderedPackages(state.requirements)
		key, candidate := s.nextChoice(p, keys)
		if candidate == nil {
			if err := s.validateGraph(p.selected, state); err != nil {
				var all []versionTerm
				for _, key := range orderedPackages(p.selected) {
					all = append(all, versionTerm{key, exactVersion(p.selected[key].rank), true})
				}
				p.add(&incompatibility{terms: all, err: err})
				continue
			}
			return p.selected, state, nil
		}
		if err := s.loadCandidate(candidate, state.paths[key]); err != nil {
			return nil, nil, err
		}
		host, target := s.platform(key)
		if !supported(candidate.manifest, host, target, s.job.row.Conditions) {
			err := fmt.Errorf("TARGET_UNSUPPORTED: %s: %s has no supported library or host tool for %s", state.paths[key], candidate.id, target)
			p.add(&incompatibility{terms: []versionTerm{{key, exactVersion(candidate.rank), true}}, err: err})
			continue
		}
		p.decide(key, candidate)
		if candidate.local != nil && len(s.upgradePackages) == 0 {
			s.decideForcedLocals(p, keys)
		}
	}
}

// Propagation may have already fixed many sibling path dependencies to
// a single rank. Selecting them cannot narrow any domain further. Keep a
// separate trail entry for each choice so later conflicts can still undo
// them, but derive their outgoing edges in one traversal. Never speculate
// on a registry fetch, an alternate source, or an unsupported target.
func (s *solver) decideForcedLocals(p *pubgrub, keys []packageKey) {
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		if len(domain) != 1 || domain[0].lo < 1 || domain[0].hi != domain[0].lo+1 {
			continue
		}
		choices := s.catalog(key).choices
		if domain[0].lo > len(choices) {
			continue
		}
		candidate := choices[domain[0].lo-1]
		if candidate.local == nil || candidate.snapshot != nil || candidate.direct != nil || candidate.manifest == nil {
			continue
		}
		host, target := s.platform(key)
		if supported(candidate.manifest, host, target, s.job.row.Conditions) {
			p.decide(key, candidate)
		}
	}
}

func (s *solver) nextChoice(p *pubgrub, keys []packageKey) (packageKey, *choice) {
	var next packageKey
	var preferred *choice
	least := 0
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		var best *choice
		count := 0
		for _, candidate := range s.catalog(key).choices {
			if !domain.contains(candidate.rank) {
				continue
			}
			count++
			if best == nil || s.betterChoice(key, candidate, best) {
				best = candidate
			}
		}
		if best != nil && s.upgradePackages[key.name] {
			return key, best
		}
		if best != nil && (preferred == nil || count < least) {
			next, preferred, least = key, best, count
		}
	}
	return next, preferred
}

func (s *solver) validateGraph(selected map[packageKey]*choice, state *solutionState) error {
	for _, key := range orderedPackages(state.requirements) {
		if key == state.root {
			continue
		}
		chosen := selected[key]
		if chosen == nil {
			return conflict(key, state.requirements[key])
		}
		host, target := s.platform(key)
		if err := checkDependencyTargets(chosen, state.requirements[key], key.context, target, func(t model.Target) bool {
			return model.MatchesFeatureConditions(t.When, host, target, s.job.row.Conditions, state.features[key])
		}); err != nil {
			return err
		}
		if chosen.manifest.Build.Driver == "prebuilt" {
			artifact, err := chosen.manifest.SelectPrebuiltArtifact(host, target, s.job.row.Conditions, state.features[key])
			if err != nil {
				return fmt.Errorf("%s: %w", state.paths[key], err)
			}
			if state.artifacts == nil {
				state.artifacts = make(map[packageKey]*model.PrebuiltArtifact)
			}
			state.artifacts[key] = artifact
		}
	}
	return checkCycles(state)
}

func (s *solver) platform(key packageKey) (host, target string) {
	if key.context == "host" {
		return s.job.row.Host, s.job.row.Host
	}
	return s.job.row.Host, s.job.row.Target
}

func (s *solver) snapshot(name string) (*registry.Snapshot, error) {
	if snapshot := s.snapshots[name]; snapshot != nil {
		return snapshot, nil
	}
	var snapshot *registry.Snapshot
	var err error
	if s.pinned != nil {
		pin := s.pinned.snapshot(name)
		if pin == nil {
			return nil, fmt.Errorf("LOCK_INVALID: missing registry snapshot for %q", name)
		}
		if pin.Kind == registry.SparseKind {
			var versions []registry.Version
			for _, record := range s.pinned.Packages {
				if !strings.HasPrefix(record.ID, name+"/") {
					continue
				}
				version, err := record.version(name)
				if err != nil {
					return nil, err
				}
				versions = append(versions, version)
			}
			snapshot, err = s.store.LockedSparseSnapshotWithProofs(*pin, versions)
		} else {
			snapshot, err = s.store.Snapshot(name, pin.SHA256)
		}
	} else {
		snapshot, err = s.store.Snapshot(name, "")
	}
	if err != nil {
		return nil, err
	}
	if s.previous != nil {
		if prior := s.previous.snapshot(name); prior != nil && prior.Signed && !snapshot.Signed {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %q previously used signed metadata and now presents an unsigned snapshot", name)
		}
	}
	s.snapshots[name] = snapshot
	return snapshot, nil
}

func (s *solver) parsedVersion(version string) *semver.Version {
	v, found := s.versions[version]
	if !found {
		v, _ = semver.StrictNewVersion(version)
		s.versions[version] = v
	}
	return v
}

func (s *solver) versionAllowed(version, req string) bool {
	v := s.parsedVersion(version)
	constraints, err := s.constraint(req)
	return v != nil && err == nil && constraints.Check(v)
}

func (s *solver) constraint(req string) (*semver.Constraints, error) {
	if req == "" {
		req = "*"
	}
	if constraints := s.constraints[req]; constraints != nil {
		return constraints, nil
	}
	constraints, err := semver.NewConstraint(req)
	if err == nil {
		s.constraints[req] = constraints
	}
	return constraints, err
}

func (s *solver) requirement(key packageKey, current *choice, alias string, dep model.Dependency, context string, features []string, path string) (requirement, error) {
	dir := current.dependencyDirectory()
	archiveRoot, archiveOwner := current.archiveProject()
	if archiveRoot != "" && dep.Workspace {
		return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: an authenticated archive dependency cannot inherit the consumer workspace configuration", path)
	}
	dep, dir = s.workspace.inherit(alias, dep, dir)
	input, dir, overridden := s.workspace.override(alias, dep, dir)
	source := input.Registry
	if input.Prefix != "" {
		if archiveRoot != "" || current.local == nil || dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: SDK prefixes must be declared by the consumer workspace", path)
		}
		location, err := cleanPath(dir, input.Prefix)
		if err != nil {
			return requirement{}, err
		}
		source = prefixSource + location
	} else if input.URL != "" {
		source = s.directSource(alias, input, dir)
	} else if input.Path != "" {
		if dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: published recipe has workspace-relative path %q", path, input.Path)
		}
		var err error
		if archiveRoot != "" && s.workspace.manifest.Overrides[alias].Path == "" {
			source, err = s.archivedPath(archiveRoot, archiveOwner, dir, input.Path)
		} else {
			source, err = cleanPath(dir, input.Path)
			if err == nil && s.workspace.locals[source] == nil {
				s.workspace.loadPath(dir, input.Path)
			}
		}
		if err != nil {
			return requirement{}, err
		}
	}
	if source == "" {
		var err error
		if s.pinned != nil {
			id := s.preferred[packageKey{context, alias}]
			var found bool
			source, _, found = strings.Cut(id, "/")
			if !found || !model.ValidName(source) {
				return requirement{}, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no locked registry source for %q", path, alias)}
			}
		} else {
			if s.defaultRegistry == "" {
				s.defaultRegistry, err = s.store.DefaultSource()
			}
			source = s.defaultRegistry
		}
		if err != nil {
			return requirement{}, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
	}
	if input.Version != "" {
		if _, err := s.constraint(input.Version); err != nil {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: invalid version constraint %q: %w", path, input.Version, err)
		}
	}
	override := ""
	if overridden {
		location := source
		if input.URL != "" {
			location = directPrefix + input.SHA256
		} else if filepath.IsAbs(location) {
			location = relative(s.workspace.root, location)
		}
		override = "workspace.overrides." + alias + " -> " + location + "@" + versionDisplay(input.Version)
	}
	return requirement{
		parent: key, child: packageKey{context, alias}, alias: alias,
		source: source, original: versionDisplay(dep.Version), version: input.Version, public: dep.Public,
		features: unique(append(slices.Clone(dep.Features), features...)), components: dep.Components,
		override: override, path: path,
	}, nil
}

func versionDisplay(version string) string {
	if version == "" {
		return "*"
	}
	return version
}

func packageID(source string, version registry.Version) string {
	return fmt.Sprintf("%s/%s@%s#%d", source, version.Name, version.Version, version.Revision)
}

func conflict(key packageKey, reqs []requirement) error {
	ordered := slices.Clone(reqs)
	slices.SortFunc(ordered, func(a, b requirement) int {
		if order := strings.Count(a.path, " -> ") - strings.Count(b.path, " -> "); order != 0 {
			return order
		}
		return strings.Compare(a.path, b.path)
	})
	var details []string
	for _, req := range ordered {
		item := fmt.Sprintf("%s requires %s", req.path, versionDisplay(req.version))
		if len(req.features) > 0 {
			item += " with features " + strings.Join(req.features, ", ")
		}
		if req.override != "" {
			item += " (" + req.override + ")"
		}
		details = append(details, item)
	}
	return fmt.Errorf("VERSION_CONFLICT: %s (%s): %s", key.name, key.context, strings.Join(details, "; "))
}

func orderedPackages[V any](entries map[packageKey]V) []packageKey {
	keys := make([]packageKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b packageKey) int {
		if order := strings.Compare(a.context, b.context); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	return keys
}
