package build

import (
	"cmp"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"cpx/internal/actioncache"
	"cpx/internal/model"
)

const exportReceiptPath = "share/cpx/build-receipt.json"

type exportTrace struct {
	evidence      map[string]model.ComponentEvidence
	components    map[string]bool
	externalRoots []actioncache.ImmutableRoot
	mu            sync.Mutex
	actions       []exportAction
	generated     []exportGeneratedHeader
	prebuilt      []exportPrebuiltComponent
}

type exportBuildReceipt struct {
	Format             int                       `json:"format"`
	InstallationSHA256 string                    `json:"install_sha256"`
	Target             string                    `json:"target"`
	Profile            string                    `json:"profile"`
	Toolchain          string                    `json:"toolchain"`
	CompilerTarget     string                    `json:"compiler_target,omitempty"`
	Actions            []exportAction            `json:"actions"`
	GeneratedHeaders   []exportGeneratedHeader   `json:"generated_headers,omitempty"`
	PrebuiltComponents []exportPrebuiltComponent `json:"prebuilt_components,omitempty"`
}

type exportPrebuiltComponent struct {
	Component string `json:"component"`
	SHA256    string `json:"sha256"`
}

type exportAction struct {
	Component   string              `json:"component"`
	Kind        string              `json:"kind"`
	ToolID      string              `json:"tool_id"`
	Directory   string              `json:"directory"`
	Arguments   []string            `json:"arguments"`
	Environment []string            `json:"environment,omitempty"`
	Features    []string            `json:"features,omitempty"`
	Settings    []exportSetting     `json:"settings,omitempty"`
	Inputs      []exportActionInput `json:"inputs,omitempty"`
	SearchRoots []string            `json:"search_roots,omitempty"`
	Outputs     []string            `json:"outputs,omitempty"`
}

type exportActionInput struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type exportSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type exportGeneratedHeader struct {
	Component   string                 `json:"component"`
	Path        string                 `json:"path"`
	InstallPath string                 `json:"install_path,omitempty"`
	SHA256      string                 `json:"sha256"`
	Public      bool                   `json:"public"`
	Probes      []exportGeneratedProbe `json:"probes,omitempty"`
	Template    string                 `json:"template,omitempty"`
	TemplateSHA string                 `json:"template_sha256,omitempty"`
}

type exportGeneratedProbe struct {
	Macro string `json:"macro"`
	Value string `json:"value"`
	Style string `json:"style,omitempty"`
}

func (t *exportTrace) addDependencyRoot(workspace string, u *unit) {
	if t.evidence == nil {
		t.evidence = map[string]model.ComponentEvidence{}
	}
	input := model.ComponentEvidence{SourceID: u.nodeID, SourceTree: u.sourceTreeSHA256, Patches: u.sourcePatches}
	if u.prebuilt != nil {
		input.Prebuilt = u.prebuilt.sdk.SHA256
	}
	t.evidence[u.pkg+"/"+u.name] = input
	if u.prebuilt != nil {
		evidence := exportPrebuiltComponent{Component: u.pkg + "/" + u.name, SHA256: u.prebuilt.sdk.SHA256}
		if !slices.Contains(t.prebuilt, evidence) {
			t.prebuilt = append(t.prebuilt, evidence)
		}
	}
	if exportWithin(workspace, u.dir) {
		return
	}
	name := actioncache.DependencyPath + "local/" + u.pkg
	if u.sourceTreeSHA256 != "" {
		name = actioncache.DependencyPath + u.sourceTreeSHA256
	}
	if u.prebuilt != nil {
		name = actioncache.DependencyPath + "sdk/" + u.prebuilt.sdk.SHA256
	}
	root := actioncache.ImmutableRoot{Path: u.dir, LogicalPath: name}
	if !slices.Contains(t.externalRoots, root) {
		t.externalRoots = append(t.externalRoots, root)
	}
}

func (t *exportTrace) recordAction(action actioncache.Action, stage string, keys ...string) {
	component := action.Package + "/" + action.TargetName
	if !t.components[component] {
		return
	}
	// Extra mappings belong only to the receipt. The actual action continues
	// hashing mutable dependencies and its own canonical arguments unchanged.
	// Cache keys also cover directory discovery, including earlier SDK
	// generations written beneath workspace search roots.
	action.ImmutableRoots = append(slices.Clone(action.ImmutableRoots), t.externalRoots...)
	action.StagingRoot = stage
	record := exportAction{
		Component: component, Kind: action.Kind, ToolID: exportReceiptValue(action.ToolID),
		Arguments:   exportReceiptValues(actioncache.LogicalArguments(action)),
		Environment: exportReceiptValues(actioncache.LogicalEnvironment(action)),
		Features:    exportReceiptValues(slices.Clone(action.Features)),
	}
	for _, setting := range action.Settings {
		record.Settings = append(record.Settings, exportSetting{Name: setting.Name, Value: exportReceiptValue(setting.Value)})
	}
	slices.SortFunc(record.Settings, func(a, b exportSetting) int {
		if order := cmp.Compare(a.Name, b.Name); order != 0 {
			return order
		}
		return cmp.Compare(a.Value, b.Value)
	})
	paths := []string{action.Directory}
	paths = append(paths, action.SearchRoots...)
	paths = append(paths, action.Outputs...)
	for _, input := range action.Inputs {
		paths = append(paths, cmp.Or(input.LogicalPath, input.Path))
	}
	action.Args = paths
	paths = exportReceiptValues(actioncache.LogicalArguments(action))
	record.Directory = paths[0]
	endRoots, endOutputs := 1+len(action.SearchRoots), 1+len(action.SearchRoots)+len(action.Outputs)
	record.SearchRoots, record.Outputs = paths[1:endRoots], paths[endRoots:endOutputs]
	for i, input := range action.Inputs {
		record.Inputs = append(record.Inputs, exportActionInput{Kind: input.Kind, Path: paths[endOutputs+i]})
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.actions = append(t.actions, record)
	if input, ok := t.evidence[component]; ok && len(keys) > 0 {
		input.Actions = append(input.Actions, model.ActionEvidence{Kind: action.Kind, Key: keys[0]})
		t.evidence[component] = input
	}
}

func (t *exportTrace) recordHeader(u *unit, config model.Configure, probes []exportGeneratedProbe, contents, templateSHA string) {
	component := u.pkg + "/" + u.name
	if !t.components[component] {
		return
	}
	scope := "private"
	record := exportGeneratedHeader{Component: component, Public: config.Public, SHA256: digest(contents), Probes: probes,
		Template: config.Template, TemplateSHA: templateSHA}
	if config.Public {
		scope = "public"
		record.InstallPath = path.Join(exportIncludeDir(u, "generated"), config.Header)
	}
	record.Path = path.Join(actioncache.StagingPath, "g", filepath.Base(u.generatedDir), scope, config.Header)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.generated = append(t.generated, record)
}

func (t *exportTrace) recordDeclaredHeader(u *unit, group generatedGroup, name, checksum string) {
	component := u.pkg + "/" + u.name
	if !t.components[component] {
		return
	}
	record := exportGeneratedHeader{Component: component, Public: group.public, SHA256: checksum,
		Path: path.Join(group.root.LogicalPath, name)}
	if group.public {
		record.InstallPath = path.Join(exportIncludeDir(u, "generate-"+group.name), name)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.generated = append(t.generated, record)
}

func (t *exportTrace) receipt(opt Options, installSHA256 string) exportBuildReceipt {
	// Native tasks are complete. Sorting is independent of the scheduler.
	slices.SortFunc(t.actions, func(a, b exportAction) int {
		if order := cmp.Compare(a.Component, b.Component); order != 0 {
			return order
		}
		if order := cmp.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return slices.Compare(a.Arguments, b.Arguments)
	})
	slices.SortFunc(t.generated, func(a, b exportGeneratedHeader) int {
		if order := cmp.Compare(a.Component, b.Component); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	slices.SortFunc(t.prebuilt, func(a, b exportPrebuiltComponent) int {
		return cmp.Compare(a.Component, b.Component)
	})
	return exportBuildReceipt{
		Format: 1, InstallationSHA256: installSHA256, Target: opt.Target, Profile: opt.Profile,
		Toolchain: opt.Tools.ID, CompilerTarget: opt.Tools.CompilerTarget, Actions: t.actions, GeneratedHeaders: t.generated, PrebuiltComponents: t.prebuilt,
	}
}

func exportReceiptValues(values []string) []string {
	for i, value := range values {
		values[i] = exportReceiptValue(value)
	}
	return values
}

// Key normalization marks recognized path arguments with NUL. Unknown absolute
// values may also occur inside user-defined macros and environment variables.
// Keep their identity by digest without publishing the physical spelling.
func exportReceiptValue(value string) string {
	if strings.Contains(value, "\x00native:") {
		return redactedReceiptValue(value)
	}
	for i := range len(value) {
		letter := value[i] >= 'A' && value[i] <= 'Z' || value[i] >= 'a' && value[i] <= 'z'
		if letter && i+1 < len(value) && value[i+1] == ':' &&
			(i+2 == len(value) || value[i+2] == '/' || value[i+2] == '\\') {
			return redactedReceiptValue(value)
		}
		if value[i] != '/' && value[i] != '\\' {
			continue
		}
		if i > 0 {
			previous := value[i-1]
			if previous == value[i] || previous == 0 || !strings.ContainsRune("=;,:\t\r\n \"'([{", rune(previous)) {
				continue
			}
		}
		// Debug flags already use well-known logical destinations. Other
		// values must come through the action mapper to be treated as paths.
		debugPath := strings.HasPrefix(value, "-ffile-prefix-map=") || strings.HasPrefix(value, "-fdebug-compilation-dir=")
		if !debugPath || !strings.HasPrefix(value[i:], "/cpx-") {
			return redactedReceiptValue(value)
		}
	}
	return strings.ReplaceAll(value, "\x00", "")
}

func redactedReceiptValue(value string) string {
	checksum := "sha256:" + digest(value)
	if key, _, assigned := strings.Cut(value, "="); assigned && !strings.ContainsAny(key, "/\\\x00") {
		return key + "=" + checksum
	}
	return checksum
}
