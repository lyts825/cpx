package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Environment 表示工作区内的环境策略。只有矩阵选择参与求解，
// 构建配置、目录布局和本机偏好可单独变化，无需重写锁文件。
type Environment struct {
	Extends           string            `toml:"extends,omitempty" json:"-"`
	Target            string            `toml:"target,omitempty" json:"target,omitempty"`
	Profile           string            `toml:"profile,omitempty" json:"profile,omitempty"`
	Prebuilt          string            `toml:"prebuilt,omitempty" json:"prebuilt,omitempty"`
	Layout            string            `toml:"layout,omitempty" json:"layout,omitempty"`
	Isolation         string            `toml:"isolation,omitempty" json:"isolation,omitempty"`
	Features          []string          `toml:"features" json:"features"`
	NoDefaultFeatures *bool             `toml:"no-default-features,omitempty" json:"no_default_features,omitempty"`
	Conditions        map[string]string `toml:"conditions,omitempty" json:"conditions,omitempty"`
}

// ValidEnvironmentName 限制名称长度并排除点号。保留的 default 只能使用小写，
// 避免跨文件系统出现别名。
func ValidEnvironmentName(name string) bool {
	return ValidName(name) && !strings.Contains(name, ".") && len(name) <= 64 &&
		(name == "default" || !strings.EqualFold(name, "default"))
}

// validateEnvironments 先检查名称是否仅大小写不同，再验证每个环境继承后的实际取值。
func (m *Manifest) validateEnvironments() error {
	seen := map[string]bool{}
	for _, name := range sortedKeys(m.Environments) {
		lower := strings.ToLower(name)
		if !ValidEnvironmentName(name) || seen[lower] {
			return fmt.Errorf("environments: invalid or duplicate name %q", name)
		}
		seen[lower] = true
		e, _, err := m.Environment(name)
		if err != nil {
			return err
		}
		if err := e.validate(m.Profiles); err != nil {
			return fmt.Errorf("environments.%s: %w", name, err)
		}
	}
	return nil
}

// validate 检查目标、配置引用和环境策略，拒绝同时禁用默认特性又显式选中 default。
func (e Environment) validate(profiles map[string]Profile) error {
	if e.Target != "" && !SupportedTarget(e.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", e.Target)
	}
	if e.Profile != "" {
		if _, err := EffectiveProfile(e.Profile, profiles); err != nil {
			return err
		}
	}
	if !slices.Contains([]string{"", "auto", "only", "never"}, e.Prebuilt) {
		return fmt.Errorf("invalid prebuilt %q", e.Prebuilt)
	}
	if !slices.Contains([]string{"", "strict", "inherit"}, e.Isolation) {
		return fmt.Errorf("invalid isolation %q", e.Isolation)
	}
	if !slices.Contains([]string{"", "isolated", "flat"}, e.Layout) {
		return fmt.Errorf("invalid layout %q", e.Layout)
	}
	if err := validateNames(e.Features); err != nil {
		return fmt.Errorf("features: %w", err)
	}
	if e.NoDefaultFeatures != nil && *e.NoDefaultFeatures && slices.Contains(e.Features, "default") {
		return fmt.Errorf("features includes default with no-default-features")
	}
	return ValidateMatrixConditions(e.Conditions)
}

// Environment 返回可独立修改的环境值和逐字段的声明来源。先沿 extends 检查循环与缺失父项，
// 再由祖先到子项覆盖，确保子环境的显式设置优先。
func (m *Manifest) Environment(name string) (Environment, map[string]string, error) {
	var result Environment
	sources := map[string]string{}
	var chain []string
	seen := map[string]bool{}
	for cur := name; cur != ""; {
		if seen[cur] {
			return result, nil, fmt.Errorf("environments.%s: inheritance cycle %s -> %s", name, strings.Join(chain, " -> "), cur)
		}
		seen[cur] = true
		e, ok := m.Environments[cur]
		if !ok {
			// 入口请求未声明的 default 时可使用空配置，继承链上缺失的父项仍需报错。
			if name == "default" && cur == name {
				break
			}
			return result, nil, fmt.Errorf("environments.%s: unknown environment %q", name, cur)
		}
		chain = append(chain, cur)
		cur = e.Extends
	}
	for _, n := range slices.Backward(chain) {
		e := m.Environments[n]
		set := func(field string, dst *string, v string) {
			if v != "" {
				*dst = v
				sources[field] = "environments." + n
			}
		}
		set("target", &result.Target, e.Target)
		set("profile", &result.Profile, e.Profile)
		set("layout", &result.Layout, e.Layout)
		set("isolation", &result.Isolation, e.Isolation)
		set("prebuilt", &result.Prebuilt, e.Prebuilt)
		// 特性列表整体替换，显式空列表会清除继承值。条件表则逐键覆盖并保留其他键的来源。
		if e.Features != nil {
			result.Features = slices.Clone(e.Features)
			sources["features"] = "environments." + n
		}
		if e.NoDefaultFeatures != nil {
			v := *e.NoDefaultFeatures
			result.NoDefaultFeatures = &v
			sources["no-default-features"] = "environments." + n
		}
		for k, v := range e.Conditions {
			if result.Conditions == nil {
				result.Conditions = map[string]string{}
			}
			result.Conditions[k] = v
			sources["conditions."+k] = "environments." + n
		}
	}
	return result, sources, nil
}

// EnvironmentDigest 把环境、工作区默认目标和所选配置一同纳入摘要。这样即使依赖锁保持有效，
// 本地环境也能识别影响构建的变化。摘要中不写入工作区的绝对路径。
func (m *Manifest) EnvironmentDigest(name, profile string) (string, error) {
	e, _, err := m.Environment(name)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{e, m.Workspace.DefaultTarget, m.Profiles[profile]})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
