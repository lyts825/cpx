package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

type nativeGeneratorTool struct {
	executable   string
	runtimeFiles []string
	inputs       []actioncache.Input
}

func runNativeGenerator(ctx context.Context, invocation generatorInvocation) error {
	if invocation.tool == nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q has no admitted host executable", invocation.declaration.Name)
	}
	return platform.RunGeneratorCommand(ctx, platform.GeneratorCommand{
		Executable: invocation.tool.executable, RuntimeFiles: invocation.tool.runtimeFiles,
		Inputs: invocation.inputs, Outputs: invocation.outputs, Arguments: invocation.declaration.Args,
	})
}

type nativeGeneratorStateKey struct{}
type nativeGeneratorStackKey string

type nativeGeneratorBuild struct {
	done chan struct{}
	tool *nativeGeneratorTool
	err  error
}

type nativeGeneratorState struct {
	mu       sync.Mutex
	prepared map[string]*nativeGeneratorBuild
	releases []func() error
}

func ownNativeGeneratorTools(ctx context.Context) (context.Context, func() error) {
	state := &nativeGeneratorState{prepared: make(map[string]*nativeGeneratorBuild)}
	closeTools := func() (err error) {
		for _, release := range slices.Backward(state.releases) {
			err = errors.Join(err, release())
		}
		return err
	}
	return context.WithValue(ctx, nativeGeneratorStateKey{}, state), closeTools
}

func prepareNativeGeneratorTool(ctx context.Context, graph model.Graph, declaringNodeID, selector string, opt Options, work string) (*nativeGeneratorTool, error) {
	hostGraph, err := nativeGeneratorGraph(graph, declaringNodeID, selector, opt)
	if err != nil {
		return nil, err
	}
	state, ok := ctx.Value(nativeGeneratorStateKey{}).(*nativeGeneratorState)
	if !ok {
		return nil, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q has no owning build session", selector)
	}
	identity := nativeGeneratorIdentity(hostGraph, opt.Profile)
	stack := nativeGeneratorStackKey(identity)
	if ctx.Value(stack) != nil {
		return nil, fmt.Errorf("DEPENDENCY_CYCLE: native generator %q repeats host tool %s/%s", selector, hostGraph.Root, hostGraph.TargetName)
	}
	state.mu.Lock()
	if previous := state.prepared[identity]; previous != nil {
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-previous.done:
			return previous.tool, previous.err
		}
	}
	entry := &nativeGeneratorBuild{done: make(chan struct{})}
	state.prepared[identity] = entry
	state.mu.Unlock()
	defer close(entry.done)

	var release func() error
	entry.tool, release, entry.err = buildNativeGeneratorTool(context.WithValue(ctx, stack, true), hostGraph, opt, work)
	if release != nil {
		state.mu.Lock()
		state.releases = append(state.releases, release)
		state.mu.Unlock()
	}
	return entry.tool, entry.err
}

func nativeGeneratorGraph(graph model.Graph, declaringNodeID, selector string, opt Options) (model.Graph, error) {
	if !opt.AllowNativeTools {
		return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q requires --allow-native-tools", selector)
	}
	alias, name, separated := strings.Cut(selector, "/")
	if !separated || !model.ValidName(alias) || !model.ValidName(name) {
		return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q must identify a build dependency and bin target", selector)
	}
	if graph.Host != toolchain.HostTarget() {
		return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q requires host %s on this %s machine", selector, graph.Host, toolchain.HostTarget())
	}
	declaring := graph.Nodes[declaringNodeID]
	if !workspaceGeneratorNode(declaring, opt.Root) {
		return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q must be declared by a package in this workspace", selector)
	}
	var picked *model.Node
	var edgeID string
	for _, edge := range declaring.Deps {
		if edge.Name != alias || edge.Context != "host" || !edge.BuildOnly {
			continue
		}
		if edgeID != "" {
			return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q has an ambiguous build dependency", selector)
		}
		if len(edge.Components) != 0 && !slices.Contains(edge.Components, name) {
			return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q is outside the resolved build dependency's components", selector)
		}
		picked, edgeID = graph.Nodes[edge.ID], edge.ID
	}
	if !strings.HasPrefix(edgeID, "host:") || !workspaceGeneratorNode(picked, opt.Root) && !verifiedGeneratorPort(picked) {
		return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q must use a workspace or verified source host build dependency", selector)
	}
	for _, target := range picked.Manifest.Targets {
		if target.Name == name && target.Kind == "bin" && model.MatchesFeatureConditions(target.When, graph.Host, graph.Host, graph.Conditions, picked.Features) {
			graph.Root, graph.TargetName, graph.Target = edgeID, name, graph.Host
			return graph, nil
		}
	}
	return model.Graph{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q has no matching native bin target for %s", selector, graph.Host)
}

func verifiedGeneratorPort(node *model.Node) bool {
	return node != nil && node.Manifest != nil && node.Manifest.Port.Name != "" && node.Manifest.Build.Driver == "native" &&
		node.Dir != "" && node.SourceTreeImmutable && node.Prebuilt == nil
}

func workspaceGeneratorNode(node *model.Node, root string) bool {
	if node == nil || !node.WorkspaceMember || node.Manifest == nil || node.Prebuilt != nil || node.Dir == "" ||
		node.Manifest.Package.Name == "" || node.Manifest.Build.Driver != "" && node.Manifest.Build.Driver != "native" {
		return false
	}
	workspace, err := platform.CanonicalPath(root)
	if err != nil {
		return false
	}
	directory, err := platform.CanonicalPath(node.Dir)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(workspace, directory)
	return err == nil && filepath.IsLocal(relative)
}

func nativeGeneratorIdentity(graph model.Graph, profile string) string {
	type nodeIdentity struct {
		ID, Directory string
		Features      []string
		Deps          []model.Edge
		BuildEdges    []string
	}
	var nodes []nodeIdentity
	for _, id := range slices.Sorted(maps.Keys(graph.Nodes)) {
		if !strings.HasPrefix(id, "host:") {
			continue
		}
		node := graph.Nodes[id]
		if node == nil {
			continue
		}
		var buildEdges []string
		for _, edge := range node.Deps {
			if edge.BuildOnly {
				buildEdges = append(buildEdges, edge.Name+"/"+edge.ID)
			}
		}
		nodes = append(nodes, nodeIdentity{id, node.Dir, node.Features, node.Deps, buildEdges})
	}
	encoded, _ := json.Marshal([]any{graph.Root, graph.TargetName, graph.Host, profile, graph.Conditions, nodes})
	return digest(string(encoded))
}

func buildNativeGeneratorTool(ctx context.Context, graph model.Graph, opt Options, work string) (_ *nativeGeneratorTool, release func() error, resultErr error) {
	consumerTarget := opt.Target
	opt.Target, opt.Export, opt.DependenciesOnly, opt.SyncOnly = graph.Host, false, false, false
	if opt.Tools == nil || opt.Tools.Target != graph.Host {
		if err := toolchain.RequirePin(opt.Root, opt.CacheDir, graph.Host, nil); err != nil {
			return nil, nil, err
		}
		tools, err := toolchain.OpenContext(ctx, opt.CacheDir, graph.Host, false)
		if err != nil {
			return nil, nil, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: open toolchain for build host %s: %w", graph.Host, err)
		}
		defer func() { resultErr = errors.Join(resultErr, tools.Close()) }()
		if err := toolchain.RequirePin(opt.Root, opt.CacheDir, graph.Host, tools); err != nil {
			return nil, nil, err
		}
		opt.Tools = tools.WithCompilerDefaults()
	}
	workspace, err := model.LoadManifest(opt.Root)
	if err != nil {
		return nil, nil, err
	}
	profile, err := model.EffectiveWorkspaceProfile(opt.Profile, workspace.Profiles, graph.Nodes[graph.Root].Manifest.Profiles)
	if err != nil {
		return nil, nil, err
	}
	if consumerTarget == model.MSVCTarget && graph.Host != model.MSVCTarget {
		profile.CRT = ""
	}
	plan, err := planGraph(graph, graph.Host, profile, false)
	if err != nil {
		return nil, nil, err
	}
	if err := selectRuntime(opt.Tools, plan); err != nil {
		return nil, nil, err
	}
	if err := validatePrebuiltPlan(ctx, opt.Tools, plan); err != nil {
		return nil, nil, err
	}
	return stageNativeGeneratorTool(ctx, opt, work, plan)
}

func stageNativeGeneratorTool(ctx context.Context, opt Options, work string, hostPlan *plan) (_ *nativeGeneratorTool, release func() error, resultErr error) {
	stage := newNativeStage(work)
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, stage.close())
			release = nil
		}
	}()
	if err := stage.prepare(); err != nil {
		return nil, nil, err
	}
	plans := []*plan{hostPlan}
	generated, err := prepareGeneratedInputs(ctx, opt, filepath.Join(stage.path, "host"), plans, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, generated.close()) }()
	cache, err := actioncache.OpenSession(ctx, opt.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	env, err := cleanEnvironment(opt)
	if err != nil {
		return nil, nil, err
	}
	b := executor{opt: opt, stage: stage.path, env: env, snapshot: actioncache.SearchSnapshotFor(ctx),
		scratch: stage, cache: cache, outputs: new(sync.Map)}
	products := filepath.Join(stage.path, "p")
	outputs, _, err := b.executePlans(ctx, plans, products)
	if err != nil {
		return nil, nil, err
	}
	if err := generated.verify(ctx); err != nil {
		return nil, nil, err
	}
	if err := stageProducts(ctx, products, outputs); err != nil {
		return nil, nil, err
	}
	tool := &nativeGeneratorTool{executable: hostPlan.root.output}
	if hostPlan.runtimeFile != "" {
		tool.runtimeFiles = append(tool.runtimeFiles, hostPlan.runtimeFile)
	}
	for _, u := range hostPlan.units {
		if u != hostPlan.root && u.kind == "sharedlib" {
			tool.runtimeFiles = append(tool.runtimeFiles, u.output)
		}
		tool.runtimeFiles = append(tool.runtimeFiles, u.runtimeFiles...)
	}
	tool.runtimeFiles = unique(tool.runtimeFiles)
	for i, file := range append([]string{tool.executable}, tool.runtimeFiles...) {
		tool.inputs = append(tool.inputs, actioncache.Input{Path: file, Kind: "generator-tool", LogicalPath: fmt.Sprintf("/cpx-generator-tool/%d/%s", i, filepath.Base(file))})
	}
	if err := stage.sandbox.close(); err != nil {
		return nil, nil, err
	}
	return tool, stage.close, nil
}
