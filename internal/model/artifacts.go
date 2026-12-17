package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
)

// PrebuiltArtifact 固定一个 SDK 变体的选用条件和内容。归档、展开目录与安装凭据分别校验，
// 下载地址仅用于取回文件，不参与这里的 JSON 表示。
type PrebuiltArtifact struct {
	When               map[string]string `toml:"when,omitempty"`
	URLs               []string          `toml:"urls,omitempty" json:"-"`
	SHA256             string            `toml:"sha256"`
	TreeSHA256         string            `toml:"tree-sha256"`
	ReceiptSHA256      string            `toml:"receipt-sha256"`
	ReceiptProofSHA256 string            `toml:"receipt-proof-sha256,omitempty" json:",omitempty"`
	ABIContract        PrebuiltABI       `toml:"abi-contract"`
}

// PrebuiltABI 声明配方承诺的接口类型。跨 C++ 边界时还须指定运行库的链接方式。
type PrebuiltABI struct {
	ABI        string `toml:"abi"`
	CXXRuntime string `toml:"cxx-runtime,omitempty"`
}

// VariantID 仅用选择条件标识变体。空表和缺省表等价，更新同一规则下的归档不会改变规则标识。
func (a PrebuiltArtifact) VariantID() string {
	when := a.When
	if len(when) == 0 {
		when = nil
	}
	encoded, _ := json.Marshal(when)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// ValidatePrebuiltArtifactDraft 供发布前检查草稿。允许暂缺将由打包阶段计算的摘要，
// 已给出的值仍要校验。
func ValidatePrebuiltArtifactDraft(a *PrebuiltArtifact) error {
	return validatePrebuiltArtifact(a, true)
}

// validatePrebuiltArtifact 校验选择条件和来源，规范化摘要与 ABI 拼写。
// C 接口不能附带 C++ 运行库要求，
// C++ 接口则必须明确选择静态或动态运行库。
func validatePrebuiltArtifact(a *PrebuiltArtifact, draft bool) error {
	if err := validateConditions(a.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if v := a.When["profile"]; v != "" && !ValidName(v) {
		return fmt.Errorf("invalid artifact profile %q", v)
	}
	for _, key := range []string{"linkage", "cxx-runtime"} {
		if v := a.When[key]; v != "" && v != "static" && v != "shared" {
			return fmt.Errorf("artifact %s must be static or shared", key)
		}
	}
	if err := validateSourceURLs("urls", a.URLs); err != nil {
		return err
	}
	for _, pin := range []struct {
		name  string
		value *string
	}{
		{"sha256", &a.SHA256}, {"tree-sha256", &a.TreeSHA256}, {"receipt-sha256", &a.ReceiptSHA256},
	} {
		if err := validateSourcePin(pin.name, pin.value, draft); err != nil {
			return err
		}
	}
	if err := validateSourcePin("receipt-proof-sha256", &a.ReceiptProofSHA256, true); err != nil {
		return err
	}
	switch a.ABIContract.ABI {
	case "c":
		if a.ABIContract.CXXRuntime != "" {
			return fmt.Errorf("a C abi-contract cannot specify cxx-runtime")
		}
	case "cxx", "c++":
		a.ABIContract.ABI = "c++"
		if !slices.Contains([]string{"static", "shared"}, a.ABIContract.CXXRuntime) {
			return fmt.Errorf("a C++ abi-contract requires cxx-runtime = static or shared")
		}
	default:
		return fmt.Errorf("abi-contract.abi must be c or c++")
	}
	return nil
}

// validatePrebuiltArtifacts 按规则标识拒绝完全重复的变体。
// 只有原生配方可用构建期配置筛选产物，
// 不同规则是否重叠还要在具体选择时判断。
func validatePrebuiltArtifacts(m *Manifest) error {
	if len(m.Artifacts) == 0 {
		return fmt.Errorf("build.driver = prebuilt requires at least one artifact")
	}
	seen := make(map[string]int, len(m.Artifacts))
	for i := range m.Artifacts {
		artifact := &m.Artifacts[i]
		if m.Build.Driver == "prebuilt" && (artifact.When["profile"] != "" || artifact.When["linkage"] != "" || artifact.When["cxx-runtime"] != "") {
			return fmt.Errorf("artifacts[%d]: build-time selectors require a native recipe", i)
		}
		if err := validatePrebuiltArtifact(artifact, false); err != nil {
			return fmt.Errorf("artifacts[%d]: %w", i, err)
		}
		key := artifact.VariantID()
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("artifacts[%d] duplicates the selection rule of artifacts[%d]", i, previous)
		}
		seen[key] = i
	}
	return nil
}

// SelectPrebuiltArtifact 按主机、目标、条件和特性选择唯一变体。匹配到第二项立即报歧义，
// 避免清单顺序影响结果。返回的指针指向原清单中的条目。
func (m *Manifest) SelectPrebuiltArtifact(host, target string, conditions map[string]string, features []string) (*PrebuiltArtifact, error) {
	var selected *PrebuiltArtifact
	for i := range m.Artifacts {
		candidate := &m.Artifacts[i]
		if !MatchesFeatureConditions(candidate.When, host, target, conditions, features) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("PREBUILT_VARIANT_AMBIGUOUS: %s has multiple artifacts for host=%s target=%s features=%v", m.Port.Name, host, target, features)
		}
		selected = candidate
	}
	if selected == nil {
		return nil, fmt.Errorf("PREBUILT_VARIANT_MISSING: %s has no artifact for host=%s target=%s features=%v", m.Port.Name, host, target, features)
	}
	return selected, nil
}

// validatePrebuiltTarget 将库文件、导入库和运行时文件限制在适用的驱动与目标类型内，
// 同时检查路径合法性及跨平台文件名冲突。
func validatePrebuiltTarget(t Target, prebuilt bool) error {
	if !prebuilt {
		if t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "" || t.PrebuiltRuntimeFiles != nil {
			return fmt.Errorf("prebuilt file fields require build.driver = prebuilt")
		}
		return nil
	}
	if !LibraryTarget(t.Kind) {
		return fmt.Errorf("prebuilt driver requires a library target")
	}
	if t.Kind == "header-only" && (t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "") ||
		t.Kind == "staticlib" && t.PrebuiltImportLibrary != "" {
		return fmt.Errorf("prebuilt library and import library must match the target kind %q", t.Kind)
	}
	for _, file := range []string{t.PrebuiltLibrary, t.PrebuiltImportLibrary} {
		if file != "" {
			if err := validateSourcePath(file, false); err != nil {
				return err
			}
		}
	}
	seen := make(map[string]bool, len(t.PrebuiltRuntimeFiles))
	for _, file := range t.PrebuiltRuntimeFiles {
		if err := validateSourcePath(file, false); err != nil {
			return err
		}
		key := foldSourcePath(file)
		if seen[key] {
			return fmt.Errorf("duplicate prebuilt runtime file %q", file)
		}
		seen[key] = true
	}
	return nil
}

// MatchesPrebuiltFiles 只核对配方显式声明的路径。运行时文件按集合比较，
// 省略列表表示由 SDK 决定，显式空列表则要求 SDK 不提供运行时文件。
func (t Target) MatchesPrebuiltFiles(component PrebuiltComponent) bool {
	if t.PrebuiltLibrary != "" && t.PrebuiltLibrary != component.Library ||
		t.PrebuiltImportLibrary != "" && t.PrebuiltImportLibrary != component.ImportLibrary {
		return false
	}
	if t.PrebuiltRuntimeFiles == nil {
		return true
	}
	want, actual := slices.Clone(t.PrebuiltRuntimeFiles), slices.Clone(component.RuntimeFiles)
	slices.Sort(want)
	slices.Sort(actual)
	return slices.Equal(want, actual)
}
