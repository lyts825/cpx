package resolve

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// derive 从当前根包重新计算可达图。新入边可能启用更多特性和组件，
// 因此已选节点也可能重新入队，直到请求和可见依赖不再变化。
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
			// 入边已足以表达冲突。由约束传播解释原因，避免提前读取这个候选的下游元数据。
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
			// 先判断平台是否有潜在可用目标，再按当前特性找出真正参与本轮推导的组件。
			if err := checkDependencyTargets(current, reqs, key.context, target, func(t model.Target) bool {
				return potentialTarget(t.When, host, target, s.job.row.Conditions)
			}); err != nil {
				return state, graphConflict{key, err}
			}
			targets = dependencyRoots(current.manifest, reqs, key.context, func(t model.Target) bool {
				return model.MatchesFeatureConditions(t.When, host, target, s.job.row.Conditions, features)
			})
			if len(targets) == 0 {
				// 后续入边仍可能启用组件需要的特性。当前没有选中的组件时，先不引入它的下游依赖。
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
		// 普通依赖沿用当前上下文，构建依赖始终切换到主机。
		// 开发依赖只从根测试目标进入，不能传递给包的消费方。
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
				// 受特性或组件选择影响的边可能在回退后消失。构造规则时需要附上触发它的前提。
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
				// 同一节点只排队一次，出队时读取已经合并的所有请求。
				changed := state.addRequirement(req)
				if changed && selected[req.child] != nil && !inQueue[req.child] {
					inQueue[req.child] = true
					queue = append(queue, req.child)
				}
			}
		}
		state.edges[key] = edges
		// 仅在配对双方的边都实际生效时加入约束，避免配对声明反过来启用可选依赖。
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

// featureDependentVisibility 判断启用特性是否可能改变当前配置下可见的目标或平台依赖，
// 供规则复用时区分条件。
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

// addRequirement 同一父包、别名和用途的请求就地替换。新增请求、特性或组件发生变化，
// 或者出现更短的解释路径时，通知调用方重新推导子包。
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

// shorter 优先记录边数少的请求路径，同长时取字典序较小的一条以稳定诊断。
func shorter(path, prior string) bool {
	if prior == "" {
		return true
	}
	a, b := strings.Count(path, " -> "), strings.Count(prior, " -> ")
	return a < b || a == b && path < prior
}

// activeFeatures 从默认特性、根选择及所有入边扩展特性闭包。
// 分别返回本包启用的特性、被激活的依赖以及要继续传给子包的特性。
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
		// 同一特性只在发现更优解释路径时重新展开，既能终止循环引用，也能保留更短的冲突说明。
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
	// default 是展开其他特性的入口，完成互斥检查后不再作为普通特性输出。
	delete(sources, "default")
	return sortedKeys(sources), enabled, propagated, nil
}

// nativeDependencyTarget 目标侧依赖只提供库，主机侧还可提供可执行的构建工具。
func nativeDependencyTarget(t model.Target, context string) bool {
	return model.LibraryTarget(t.Kind) || context == "host" && t.Kind == "bin"
}

// potentialTarget 判断组件在特性尚未收齐时是否仍可能适用。只暂时忽略动态特性，
// 矩阵中显式指定的旧版 feature 条件仍然有效。
func potentialTarget(when map[string]string, host, target string, conditions map[string]string) bool {
	if _, hasFeaturePredicate := when["feature"]; hasFeaturePredicate {
		if _, legacy := conditions["feature"]; !legacy {
			when = maps.Clone(when)
			delete(when, "feature")
		}
	}
	return model.MatchesConditions(when, host, target, conditions)
}

// visibleDependencies 从所选组件遍历包内的库依赖，
// 同时返回可见的外部依赖和实际到达的本地目标。
// 只沿符合当前平台和特性条件的分支继续。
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
		// 未声明依赖列表时默认能看到包级依赖。显式空列表表示不自动加入这些依赖，
		// 仍要检查命中的平台分支是否补充了依赖。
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

// checkCycles 从根包深度优先检查依赖环。只把再次进入当前递归路径视为环，
// 已经完整检查过的共享子图可以跳过。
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
