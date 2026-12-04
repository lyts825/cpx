package resolve

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type dependencyRule struct {
	parent, child   packageKey
	parentRank      int
	source, version string
}

func introduction(state *solutionState, selected map[packageKey]*choice, source packageKey, features bool) []versionTerm {
	var terms []versionTerm
	seen := make(map[packageKey]bool)
	var add func(packageKey)
	add = func(key packageKey) {
		if seen[key] {
			return
		}
		seen[key] = true
		if candidate := selected[key]; candidate != nil {
			terms = append(terms, versionTerm{key, exactVersion(candidate.rank), true})
		}
		if features {
			for _, req := range state.requirements[key] {
				add(req.parent)
			}
		}
	}
	add(source)
	return terms
}

func (s *solver) addRequirements(p *pubgrub, state *solutionState) error {
	for _, key := range orderedPackages(state.requirements) {
		reqs := state.requirements[key]
		if at := slices.IndexFunc(reqs[1:], func(req requirement) bool { return req.source != reqs[0].source }); at >= 0 {
			a, b := reqs[0], reqs[at+1]
			terms := introduction(state, p.selected, a.parent, a.featureDependent)
			terms = append(terms, introduction(state, p.selected, b.parent, b.featureDependent)...)
			p.add(&incompatibility{terms: terms, err: fmt.Errorf("SOURCE_CONFLICT: %s and %s use different sources (%s, %s)", a.path, b.path, a.source, b.source)})
			continue
		}
		choices, err := s.sourceChoices(key, reqs[0].source, state.paths[key])
		var unavailable unavailableMetadata
		if errors.As(err, &unavailable) {
			return err
		}
		for _, req := range reqs {
			if !req.featureDependent {
				rule := dependencyRule{req.parent, req.child, p.selected[req.parent].rank, req.source, req.version}
				if s.staticRules[rule] {
					continue
				}
				s.staticRules[rule] = true
			}
			terms := introduction(state, p.selected, req.parent, req.featureDependent)
			allowed := projectedVersions(choices, func(candidate *choice) bool {
				return s.versionAllowed(candidate.version, req.version)
			})
			terms = append(terms, versionTerm{key, allowed, false})
			p.add(&incompatibility{terms: terms, req: &req, err: err})
		}
	}
	for _, pair := range state.pairs {
		s.addPair(p, state, pair, pair.host, pair.target)
		s.addPair(p, state, pair, pair.target, pair.host)
	}
	return nil
}

func (s *solver) addPair(p *pubgrub, state *solutionState, pair pairing, from, to packageKey) {
	selected := p.selected[from]
	if selected == nil {
		return
	}
	var source string
	var guards []versionTerm
	for _, req := range state.edges[pair.parent] {
		if req.child == from || req.child == to {
			guards = append(guards, introduction(state, p.selected, req.parent, req.featureDependent)...)
		}
		if req.child == to {
			source = req.source
		}
	}
	choices, known := s.catalog(to).bySource[source]
	if !known {
		return
	}
	allowed := projectedVersions(choices, func(candidate *choice) bool { return candidate.version == selected.version })
	guards = append(guards, versionTerm{from, exactVersion(selected.rank), true}, versionTerm{to, allowed, false})
	err := fmt.Errorf("%w; %s requires %s (host) and %s (target) at the same upstream version",
		conflict(to, state.requirements[to]), pair.path, pair.host.name, pair.target.name)
	p.add(&incompatibility{terms: guards, err: err})
}

func (i *incompatibility) diagnostic() error {
	requirements := make(map[packageKey][]requirement)
	seen := make(map[*incompatibility]bool)
	seenRequirements := make(map[string]bool)
	var origin error
	var walk func(*incompatibility)
	walk = func(clause *incompatibility) {
		if clause == nil || seen[clause] {
			return
		}
		seen[clause] = true
		if origin == nil && clause.err != nil {
			origin = clause.err
		}
		if req := clause.req; req != nil {
			identity := strings.Join([]string{req.path, req.source, req.version, strings.Join(req.features, ",")}, "\x00")
			if !seenRequirements[identity] {
				seenRequirements[identity] = true
				requirements[req.child] = append(requirements[req.child], *req)
			}
		}
		walk(clause.parents[0])
		walk(clause.parents[1])
	}
	walk(i)

	var key packageKey
	var primary []requirement
	for _, candidate := range orderedPackages(requirements) {
		if reqs := requirements[candidate]; len(reqs) > len(primary) {
			key, primary = candidate, reqs
		}
	}
	if len(primary) > 0 {
		details := conflict(key, primary)
		if origin != nil {
			return fmt.Errorf("%w; %s", origin, details)
		}
		return details
	}
	if origin != nil {
		return origin
	}
	return fmt.Errorf("VERSION_CONFLICT: dependency constraints are incompatible")
}
