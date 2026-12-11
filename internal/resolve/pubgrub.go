package resolve

import (
	"fmt"
	"sort"
	"strings"
)

type versionTerm struct {
	key      packageKey
	versions versionSet
	positive bool
}

func (t versionTerm) allowed() versionSet {
	if t.positive {
		return t.versions
	}
	return t.versions.complement()
}

func (t versionTerm) inverse() versionTerm {
	t.positive = !t.positive
	return t
}

func termFor(key packageKey, allowed versionSet) versionTerm {
	if allowed.contains(0) {
		return versionTerm{key, allowed.complement(), false}
	}
	return versionTerm{key, allowed, true}
}

// All terms in an incompatibility are forbidden from holding simultaneously.
// Leaves record the originating dependency or diagnostic. Learned clauses
// retain the two causes used to derive them.
type incompatibility struct {
	terms   []versionTerm
	parents [2]*incompatibility
	req     *requirement
	err     error
}

func normalizeTerms(terms []versionTerm) ([]versionTerm, bool) {
	byPackage := make(map[packageKey]versionSet, len(terms))
	for _, term := range terms {
		allowed := term.allowed()
		if prior, ok := byPackage[term.key]; ok {
			allowed = allowed.intersection(prior)
		}
		if len(allowed) == 0 {
			return nil, false
		}
		byPackage[term.key] = allowed
	}
	result := make([]versionTerm, 0, len(byPackage))
	for _, key := range orderedPackages(byPackage) {
		if allowed := byPackage[key]; !allVersions.subsetOf(allowed) {
			result = append(result, termFor(key, allowed))
		}
	}
	return result, true
}

type versionAssignment struct {
	term      versionTerm
	remaining versionSet
	level     int
	cause     *incompatibility
	choice    *choice
}

type solveMetrics struct {
	decisions, propagations, resolutions, partialSatisfiers, backjumps, maxJump int
}

type pubgrub struct {
	trail       []versionAssignment
	assignments map[packageKey][]int
	selected    map[packageKey]*choice
	level       int
	incompat    map[string]*incompatibility
	clauses     []*incompatibility
	byPackage   map[packageKey][]*incompatibility
	queue       []*incompatibility
	queued      map[*incompatibility]bool
	metrics     solveMetrics
}

func newPubgrub() *pubgrub {
	return &pubgrub{
		assignments: make(map[packageKey][]int), selected: make(map[packageKey]*choice),
		incompat: make(map[string]*incompatibility), byPackage: make(map[packageKey][]*incompatibility),
		queued: make(map[*incompatibility]bool),
	}
}

func (p *pubgrub) add(clause *incompatibility) bool {
	terms, possible := normalizeTerms(clause.terms)
	if !possible {
		return false
	}
	clause.terms = terms
	var fingerprint strings.Builder
	for _, term := range terms {
		fmt.Fprintf(&fingerprint, "%q/%q/%t/%v;", term.key.context, term.key.name, term.positive, term.versions)
	}
	key := fingerprint.String()
	if _, exists := p.incompat[key]; exists {
		return false
	}
	p.incompat[key] = clause
	p.clauses = append(p.clauses, clause)
	for _, term := range terms {
		p.byPackage[term.key] = append(p.byPackage[term.key], clause)
	}
	p.enqueue(clause)
	return true
}

func (p *pubgrub) enqueue(clause *incompatibility) {
	if !p.queued[clause] {
		p.queued[clause] = true
		p.queue = append(p.queue, clause)
	}
}

func (p *pubgrub) remaining(key packageKey) versionSet {
	indices := p.assignments[key]
	if len(indices) == 0 {
		return allVersions
	}
	return p.trail[indices[len(indices)-1]].remaining
}

func (p *pubgrub) assign(term versionTerm, reason *incompatibility, choice *choice) {
	remaining := p.remaining(term.key).intersection(term.allowed())
	p.assignments[term.key] = append(p.assignments[term.key], len(p.trail))
	p.trail = append(p.trail, versionAssignment{term, remaining, p.level, reason, choice})
	if choice != nil {
		p.selected[term.key] = choice
	}
	for _, clause := range p.byPackage[term.key] {
		p.enqueue(clause)
	}
}

func (p *pubgrub) decide(key packageKey, candidate *choice) {
	p.level++
	p.metrics.decisions++
	p.assign(versionTerm{key, exactVersion(candidate.rank), true}, nil, candidate)
}

func (p *pubgrub) propagate() *incompatibility {
clauses:
	for len(p.queue) > 0 {
		clause := p.queue[0]
		p.queue[0] = nil
		p.queue = p.queue[1:]
		delete(p.queued, clause)
		var undecided *versionTerm
		for i := range clause.terms {
			term := &clause.terms[i]
			domain, allowed := p.remaining(term.key), term.allowed()
			if domain.subsetOf(allowed) {
				continue
			}
			if !domain.overlaps(allowed) || undecided != nil {
				// This clause cannot propagate until a participating domain changes.
				continue clauses
			}
			undecided = term
		}
		if undecided == nil {
			return clause
		}
		p.metrics.propagations++
		p.assign(undecided.inverse(), clause, nil)
	}
	return nil
}

func (p *pubgrub) satisfier(key packageKey, wanted versionSet) int {
	indices := p.assignments[key]
	position := sort.Search(len(indices), func(i int) bool {
		return p.trail[indices[i]].remaining.subsetOf(wanted)
	})
	return indices[position]
}

// resolve follows the most recent satisfier through its cause until the
// learned clause becomes unit at an earlier level. For a partial satisfier,
// other assignments excluded the portion of its term outside the conflict
// term. Keep that exclusion in the resolvent and in the backjump calculation.
func (p *pubgrub) resolve(conflict *incompatibility) *incompatibility {
	for len(conflict.terms) > 0 {
		latest, previous := -1, 0
		var pivot versionTerm
		for _, term := range conflict.terms {
			index := p.satisfier(term.key, term.allowed())
			if index > latest {
				if latest >= 0 {
					previous = max(previous, p.trail[latest].level)
				}
				latest, pivot = index, term
			} else {
				previous = max(previous, p.trail[index].level)
			}
		}
		assignment := p.trail[latest]
		difference := assignment.term.allowed().intersection(pivot.allowed().complement())
		if len(difference) > 0 {
			p.metrics.partialSatisfiers++
			previous = max(previous, p.trail[p.satisfier(pivot.key, difference.complement())].level)
		}
		if assignment.level == 0 && assignment.cause == nil {
			return conflict
		}
		if previous < assignment.level || assignment.cause == nil {
			p.metrics.backjumps++
			p.metrics.maxJump = max(p.metrics.maxJump, p.level-previous)
			p.backjump(previous)
			p.add(conflict)
			return nil
		}
		var terms []versionTerm
		for _, parent := range []*incompatibility{conflict, assignment.cause} {
			for _, term := range parent.terms {
				if term.key != pivot.key {
					terms = append(terms, term)
				}
			}
		}
		if len(difference) > 0 {
			terms = append(terms, versionTerm{pivot.key, difference, false})
		}
		terms, _ = normalizeTerms(terms)
		p.metrics.resolutions++
		conflict = &incompatibility{terms: terms, parents: [2]*incompatibility{conflict, assignment.cause}}
	}
	return conflict
}

func (p *pubgrub) backjump(level int) {
	for i := len(p.trail) - 1; i >= 0 && p.trail[i].level > level; i-- {
		a := p.trail[i]
		key := a.term.key
		indices := p.assignments[key]
		p.assignments[key] = indices[:len(indices)-1]
		if a.choice != nil {
			delete(p.selected, key)
		}
		p.trail[i] = versionAssignment{}
		p.trail = p.trail[:i]
	}
	p.level = level
	p.queue = p.queue[:0]
	clear(p.queued)
	for _, clause := range p.clauses {
		p.enqueue(clause)
	}
}
