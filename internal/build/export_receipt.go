package build

import (
	"cmp"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/actioncache"
	"kaede/internal/model"
)

// exportReceiptPath 指定 SDK 中构建记录的安装位置，供消费方与安装清单交叉核对。
const exportReceiptPath = "share/cpx/build-receipt.json"

// exportTrace 收集选中组件的动作、生成头和预编译来源。并发任务追加记录时由互斥锁保护。
type exportTrace struct {
	evidence      map[string]model.ComponentEvidence
	components    map[string]bool
	externalRoots []actioncache.ImmutableRoot
	mu            sync.Mutex
	actions       []exportAction
	generated     []exportGeneratedHeader
	prebuilt      []exportPrebuiltComponent
}

// exportBuildReceipt 将可迁移的构建信息与安装清单的摘要关联，保留工具链及目标身份。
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

// exportPrebuiltComponent 通过组件名和 SDK 摘要记录直接复用的二进制来源。
type exportPrebuiltComponent struct {
	Component string `json:"component"`
	SHA256    string `json:"sha256"`
}

// exportAction 保存一个构建动作的规范化参数和路径，供检查工具与输入关系，不含本机动作键。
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

// exportActionInput 保留输入种类和逻辑位置，区分源文件、生成头、对象及其他工具输入。
type exportActionInput struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// exportSetting 将动作设置表示为可排序的键值项，允许同名设置有多条记录。
type exportSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// exportGeneratedHeader 记录头文件来源、内容摘要和公开性。配置头可包含探测与模板信息，
// 公开头另有安装路径。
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

// exportGeneratedProbe 保存宏的实际探测值及写出方式，区分值为零和保持未定义的宏。
type exportGeneratedProbe struct {
	Macro string `json:"macro"`
	Value string `json:"value"`
	Style string `json:"style,omitempty"`
}

// addDependencyRoot 在调度前登记组件来源与工作区外的逻辑目录，
// 预编译依赖另行保留 SDK 摘要。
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

// recordAction 仅记录选中组件的动作。对可发布记录规范化参数与路径，
// 本地证据另外保存动作键。
func (t *exportTrace) recordAction(action actioncache.Action, stage string, keys ...string) {
	component := action.Package + "/" + action.TargetName
	if !t.components[component] {
		return
	}
	// 附加映射只用于构建记录。实际动作仍按原有参数和可变依赖计算缓存键，
	// 包括搜索目录中可能出现的先前 SDK 安装代。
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
	// 复用参数的路径规范化规则，一次处理工作目录、搜索根、输出和输入，再按原始边界拆分。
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

// recordHeader 记录配置头及其探测值和模板摘要。私有头只保留构建位置，
// 公开头同时记录安装位置。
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

// recordDeclaredHeader 记录声明式生成器产出的头文件，公开输出按生成器分目录安装。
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

// receipt 汇总安装清单摘要与组件构建信息。调用前所有原生任务都应结束。
func (t *exportTrace) receipt(opt Options, installSHA256 string) exportBuildReceipt {
	// 按稳定字段排序，使并发任务的完成顺序不影响导出记录。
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

// exportReceiptValues 就地处理待导出的字符串序列，需要保留原值的调用方应先复制切片。
func exportReceiptValues(values []string) []string {
	for i, value := range values {
		values[i] = exportReceiptValue(value)
	}
	return values
}

// exportReceiptValue 识别规范化参数中的空字节路径标记，
// 并检查宏和环境变量中夹带的绝对路径。
// 无法安全公开的值改记摘要，以保留区分不同输入的能力。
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
		// 调试选项已使用约定的逻辑目标。其他路径须由动作映射器显式标记后才可保留。
		debugPath := strings.HasPrefix(value, "-ffile-prefix-map=") || strings.HasPrefix(value, "-fdebug-compilation-dir=")
		if !debugPath || !strings.HasPrefix(value[i:], "/cpx-") {
			return redactedReceiptValue(value)
		}
	}
	return strings.ReplaceAll(value, "\x00", "")
}

// redactedReceiptValue 对原始值整体计算摘要，
// 只有赋值名称本身不含路径或内部标记时才保留名称。
func redactedReceiptValue(value string) string {
	checksum := "sha256:" + digest(value)
	if key, _, assigned := strings.Cut(value, "="); assigned && !strings.ContainsAny(key, "/\\\x00") {
		return key + "=" + checksum
	}
	return checksum
}
