package resolve

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"cpx/internal/model"
)

func (s *solver) derive(selected map[packageKey]*choice, root packageKey) (*solutionState, error) {
	state := &solutionState{
		root:         root,
		requirements: make(map[packageKey][]requirement),
		edges:        make(map[packageKey][]requirement),
		features:     make(map[packageKey][]string),
		targets:      make(map[packageKey]map[string]bool),
		paths:        map[packageKey]string{root: s.job.domain},
	}
	queue := []packageKey{root}
	inQueue := map[packageKey]bool{root: true}
	for len(queue) != 0 {
		key := queue[0]
		queue = queue[1:]
		inQueue[key] = false
		current := selected[key]
		if current == nil {
			continue
		}
		reqs := state.requirements[key]
		if slices.ContainsFunc(reqs, func(req requirement) bool {
			return req.source != current.source || !s.versionAllowed(current.version, req.version)
		}) {
			// The incoming requirement is already present in the partial graph.
			// Let propagation explain the conflict before loading this candidate's children.
			continue
		}
		defaults, requested := true, []string(nil)
		if key == root {
			defaults, requested = rootFeatures(current.manifest, s.job.row)
		}
		features, enabled, propagated, err := activeFeatures(current.manifest, defaults, reqs, requested, key == root, state.paths[key])
		if err != nil {
			return state, graphConflict{key, err}
		}
		state.features[key] = features

		host, target := s.platform(key)
		targets := []model.Target{s.job.target}
		if key != root {
			if err := checkDependencyTargets(current, reqs, key.context, target, func(t model.Target) bool {
				return potentialTarget(t.When, host, target, s.job.row.Conditions)
			}); err != nil {
				return state, graphConflict{key, err}
			}
			targets = dependencyRoots(current.manifest, reqs, key.context, func(t model.Target) bool {
				return model.MatchesFeatureConditions(t.When, host, target, s.job.row.Conditions, features)
			})
			if len(targets) == 0 {
				// A later edge can enable a feature needed by a selected component.
				// Do not include this package's prerequisites until a root applies.
				state.edges[key] = nil
				delete(state.targets, key)
				continue
			}
		}
		var development map[string]model.Dependency
		if key == root && s.job.target.Kind == "test" {
			development = current.manifest.DevDependencies
		}
		visible, reachable := visibleDependencies(current.manifest, targets, key == root, host, target, s.job.row.Conditions, features)
		state.targets[key] = reachable
		_, explicitFeature := s.job.row.Conditions["feature"]
		featureVisibility := !explicitFeature && featureDependentVisibility(current.manifest, s.job.row.Conditions["profile"])
		componentVisibility := key != root && componentDependentVisibility(current.manifest, key.context)
		var edges []requirement
		aliases := make(map[string]packageKey)
		for _, list := range []struct {
			context string
			deps    map[string]model.Dependency
			build   bool
			dev     bool
		}{
			{context: key.context, deps: current.manifest.Dependencies},
			{context: "host", deps: current.manifest.BuildDependencies, build: true},
			{context: key.context, deps: development, dev: true},
		} {
			for _, name := range sortedKeys(list.deps) {
				dep := list.deps[name]
				if !list.build && !visible[name] {
					continue
				}
				if dep.Optional && !enabled[name] {
					continue
				}
				depTarget := target
				if list.build {
					depTarget = host
				}
				if !model.MatchesFeatureConditions(dep.When, host, depTarget, s.job.row.Conditions, features) {
					continue
				}
				path := state.paths[key] + " -> " + name + " (" + list.context + ")"
				req, err := s.requirement(key, current, name, dep, list.context, propagated[name], path)
				if err != nil {
					if _, unavailable := err.(unavailableMetadata); unavailable {
						return state, err
					}
					return state, graphConflict{key, err}
				}
				req.featureDependent = dep.Optional || !explicitFeature && dep.When["feature"] != "" ||
					componentVisibility || !list.build && featureVisibility
				req.dev = list.dev
				req.buildOnly = list.build
				edges = append(edges, req)
				if list.build {
					aliases["host:"+name] = req.child
				} else {
					aliases["target:"+name] = req.child
				}
				changed := state.addRequirement(req)
				if changed && selected[req.child] != nil && !inQueue[req.child] {
					inQueue[req.child] = true
					queue = append(queue, req.child)
				}
			}
		}
		state.edges[key] = edges
		if key.context == "target" {
			for _, name := range sortedKeys(current.manifest.PairedDependencies) {
				if a, exists := aliases["host:"+name]; exists {
					if b, exists := aliases["target:"+current.manifest.PairedDependencies[name]]; exists {
						pair := pairing{parent: key, host: a, target: b, path: state.paths[key]}
						if !slices.Contains(state.pairs, pair) {
							state.pairs = append(state.pairs, pair)
						}
					}
				}
			}
		}
	}
	return state, nil
}

func featureDependentVisibility(manifest *model.Manifest, profile string) bool {
	for _, target := range manifest.Targets {
		if target.When["feature"] != "" {
			return true
		}
		for _, platform := range target.Platform {
			if len(platform.Dependencies) > 0 && platform.When["feature"] != "" &&
				(platform.When["profile"] == "" || platform.When["profile"] == profile) {
				return true
			}
		}
	}
	return false
}

func (state *solutionState) addRequirement(req requirement) bool {
	pathChanged := shorter(req.path, state.paths[req.child])
	if pathChanged {
		state.paths[req.child] = req.path
	}
	prior := state.requirements[req.child]
	for i, existing := range prior {
		if req.parent != existing.parent || req.alias != existing.alias || req.buildOnly != existing.buildOnly {
			continue
		}
		changed := !slices.Equal(existing.features, req.features) || !slices.Equal(existing.components, req.components)
		prior[i] = req
		return changed || pathChanged
	}
	state.requirements[req.child] = append(prior, req)
	return true
}

func shorter(path, prior string) bool {
	if prior == "" {
		return true
	}
	a, b := strings.Count(path, " -> "), strings.Count(prior, " -> ")
	return a < b || a == b && path < prior
}

func activeFeatures(m *model.Manifest, defaults bool, reqs []requirement, rootFeatures []string, root bool, path string) ([]string, map[string]bool, map[string][]string, error) {
	type input struct {
		name string
		path string
	}
	var queue []input
	if _, ok := m.Features["default"]; defaults && ok {
		queue = append(queue, input{"default", path + " default features"})
	}
	if root {
		for _, feature := range rootFeatures {
			queue = append(queue, input{feature, path + " root features"})
		}
	}
	for _, req := range reqs {
		for _, feature := range req.features {
			queue = append(queue, input{feature, req.path})
		}
	}

	sources := make(map[string]string)
	enabled := make(map[string]bool)
	propagated := make(map[string][]string)
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		if prior, exists := sources[current.name]; exists && !shorter(current.path, prior) {
			continue
		}
		refs, exists := m.Features[current.name]
		if !exists {
			return nil, nil, nil, fmt.Errorf("FEATURE_CONFLICT: %s requests unknown feature %q", current.path, current.name)
		}
		sources[current.name] = current.path
		for _, ref := range refs {
			if name, ok := strings.CutPrefix(ref, "dep:"); ok {
				enabled[name] = true
			} else if name, feature, ok := strings.Cut(ref, "/"); ok {
				enabled[name] = true
				propagated[name] = append(propagated[name], feature)
			} else {
				queue = append(queue, input{ref, current.path})
			}
		}
	}
	for _, group := range m.MutexFeatures {
		var conflicts []string
		for _, feature := range group {
			if origin := sources[feature]; origin != "" {
				conflicts = append(conflicts, fmt.Sprintf("%q from %s", feature, origin))
			}
		}
		if len(conflicts) > 1 {
			return nil, nil, nil, fmt.Errorf("FEATURE_CONFLICT: mutually exclusive features %s", strings.Join(conflicts, ", "))
		}
	}
	delete(sources, "default")
	return sortedKeys(sources), enabled, propagated, nil
}

func nativeDependencyTarget(t model.Target, context string) bool {
	return model.LibraryTarget(t.Kind) || context == "host" && t.Kind == "bin"
}

func potentialTarget(when map[string]string, host, target string, conditions map[string]string) bool {
	if _, hasFeaturePredicate := when["feature"]; hasFeaturePredicate {
		if _, legacy := conditions["feature"]; !legacy {
			when = maps.Clone(when)
			delete(when, "feature")
		}
	}
	return model.MatchesConditions(when, host, target, conditions)
}

// Return both external dependencies and the local targets reached from the
// selected components, including transitive dependencies within the package.
func visibleDependencies(m *model.Manifest, initial []model.Target, root bool, host, target string, conditions map[string]string, features []string) (map[string]bool, map[string]bool) {
	visible := make(map[string]bool)
	libs := make(map[string]model.Target)
	for _, t := range m.Targets {
		if !model.MatchesFeatureConditions(t.When, host, target, conditions, features) {
			continue
		}
		if model.LibraryTarget(t.Kind) {
			libs[t.Name] = t
		}
	}
	visited := make(map[string]bool)
	for len(initial) > 0 {
		t := initial[0]
		initial = initial[1:]
		if visited[t.Name] {
			continue
		}
		visited[t.Name] = true
		if t.Dependencies == nil {
			for name := range m.Dependencies {
				visible[name] = true
			}
			if root && t.Kind == "test" {
				for name := range m.DevDependencies {
					visible[name] = true
				}
			}
		}
		names := slices.Clone(t.Dependencies)
		for _, p := range t.Platform {
			if model.MatchesFeatureConditions(p.When, host, target, conditions, features) {
				names = append(names, p.Dependencies...)
			}
		}
		for _, name := range names {
			if lib, exists := libs[name]; exists {
				initial = append(initial, lib)
			} else {
				visible[name] = true
			}
		}
	}
	return visible, visited
}

func checkCycles(state *solutionState) error {
	visiting := make(map[packageKey]bool)
	verified := make(map[packageKey]bool)
	var visit func(packageKey, []string) error
	visit = func(key packageKey, path []string) error {
		if visiting[key] {
			return fmt.Errorf("DEPENDENCY_CYCLE: %s", strings.Join(path, " -> "))
		}
		if verified[key] {
			return nil
		}
		visiting[key] = true
		for _, edge := range state.edges[key] {
			if err := visit(edge.child, append(path, edge.alias+" ("+edge.child.context+")")); err != nil {
				return err
			}
		}
		delete(visiting, key)
		verified[key] = true
		return nil
	}
	return visit(state.root, []string{state.paths[state.root]})
}
