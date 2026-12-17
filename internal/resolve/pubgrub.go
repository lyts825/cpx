package resolve

import (
	"fmt"
	"sort"
	"strings"
)

// versionTerm 描述对一个包的版本断言。正项要求编号落在集合内，负项要求落在集合外。
type versionTerm struct {
	key      packageKey
	versions versionSet
	positive bool
}

// allowed 将正负两种写法统一成断言成立时允许的候选集合，供传播和冲突分析使用。
func (t versionTerm) allowed() versionSet {
	if t.positive {
		return t.versions
	}
	return t.versions.complement()
}

// inverse 反转断言的真假，保留原区间。只剩一个未定项时，传播器会要求该项为假。
func (t versionTerm) inverse() versionTerm {
	t.positive = !t.positive
	return t
}

// termFor 以“不选包”的编号 0 为分界规范化断言，
// 包含 0 的集合写成负项，确保相同条件具有一致的表示。
func termFor(key packageKey, allowed versionSet) versionTerm {
	if allowed.contains(0) {
		return versionTerm{key, allowed.complement(), false}
	}
	return versionTerm{key, allowed, true}
}

// incompatibility 表示一组不能同时成立的断言。原始规则保留依赖请求或错误，
// 推导出的规则记录两个父原因，最终诊断可以沿这些关系追溯到清单。
type incompatibility struct {
	terms   []versionTerm
	parents [2]*incompatibility
	req     *requirement
	err     error
}

// normalizeTerms 同包的断言需要同时成立，因此取允许集合的交集。
// 交集为空表示这一组合本来就不可能出现，可以丢弃。恒真的项则从组合里移除。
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

// versionAssignment 记录一次选择或传播后的剩余集合、决策层级和推导原因。
// 保留每一步的结果，回退时就能直接恢复较早的状态。
type versionAssignment struct {
	term      versionTerm
	remaining versionSet
	level     int
	cause     *incompatibility
	choice    *choice
}

// solveMetrics 统计搜索中的选择、传播和冲突消解次数，另记跨层回退的最大距离。
type solveMetrics struct {
	decisions, propagations, resolutions, partialSatisfiers, backjumps, maxJump int
}

// pubgrub 保存一次求解的搜索状态。trail 按时间记录赋值，assignments 按包索引这些记录。
// 已知约束跨回退保留，只有涉及变动包的约束才需要在常规传播中重新检查。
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

// newPubgrub 为新的求解创建独立的候选选择、规则索引和传播队列，初始层级 0 留给根条件。
func newPubgrub() *pubgrub {
	return &pubgrub{
		assignments: make(map[packageKey][]int), selected: make(map[packageKey]*choice),
		incompat: make(map[string]*incompatibility), byPackage: make(map[packageKey][]*incompatibility),
		queued: make(map[*incompatibility]bool),
	}
}

// add 规范化并按内容去重冲突规则。只为首次出现的规则建立反向索引，
// 随后立即安排传播，以便它也能约束已经选定的包。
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

// enqueue 让同一条规则至多在队列中等待一次，实际处理时会读取最新的候选集合。
func (p *pubgrub) enqueue(clause *incompatibility) {
	if !p.queued[clause] {
		p.queued[clause] = true
		p.queue = append(p.queue, clause)
	}
}

// remaining 取该包最近一次赋值后的范围。尚无约束的包允许任意编号，也允许不选。
func (p *pubgrub) remaining(key packageKey) versionSet {
	indices := p.assignments[key]
	if len(indices) == 0 {
		return allVersions
	}
	return p.trail[indices[len(indices)-1]].remaining
}

// assign 收紧单个包的候选范围并记录原因。只有明确选定候选时才写入 selected，
// 区间传播本身无需读取候选的配方。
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

// decide 为主动选择开启新的决策层，后续由此推导出的赋值都记在当前层。
func (p *pubgrub) decide(key packageKey, candidate *choice) {
	p.level++
	p.metrics.decisions++
	p.assign(versionTerm{key, exactVersion(candidate.rank), true}, nil, candidate)
}

// propagate 逐条检查禁止同时成立的组合。所有项都已成立就返回冲突，
// 只剩一个未定项时强制它的反面成立，直到队列为空或发现矛盾。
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
				// 某项必为假或尚有多项未定时无法继续推导，等相关包的范围改变后再检查。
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

// satisfier 查找首次使剩余集合完全落入指定范围的赋值。调用方已确认断言成立，
// 同一条决策路径上的集合只会缩小，因此可以二分查找。
func (p *pubgrub) satisfier(key packageKey, wanted versionSet) int {
	indices := p.assignments[key]
	position := sort.Search(len(indices), func(i int) bool {
		return p.trail[indices[i]].remaining.subsetOf(wanted)
	})
	return indices[position]
}

// resolve 从冲突中最后成立的项逆推其原因，直到能回到较早的层级，
// 让学到的规则只剩一项未定。返回 nil 表示可以继续搜索，返回冲突则表示无解。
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
		// 最后一次赋值本身可能还允许冲突项以外的版本。
		// 是更早的赋值排除了这部分差集，因此计算回退层级和合并原因时都要保留这个前提。
		difference := assignment.term.allowed().intersection(pivot.allowed().complement())
		if len(difference) > 0 {
			p.metrics.partialSatisfiers++
			previous = max(previous, p.trail[p.satisfier(pivot.key, difference.complement())].level)
		}
		if assignment.level == 0 && assignment.cause == nil {
			return conflict
		}
		// 回到其他前提仍成立的最高层。新规则会阻止求解器再次走入同一组冲突选择。
		if previous < assignment.level || assignment.cause == nil {
			p.metrics.backjumps++
			p.metrics.maxJump = max(p.metrics.maxJump, p.level-previous)
			p.backjump(previous)
			p.add(conflict)
			return nil
		}
		// 用本次推导的原因替换冲突中的关键项，合并两边其余前提，必要时补回对差集的排除。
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

// backjump 逆序撤销目标层之后的赋值和具体选择。保留已经学到的约束，
// 由于多个包的范围可能同时放宽，需要重建传播队列。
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
