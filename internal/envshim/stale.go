package envshim

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
)

// WorkspaceDigest 对实际使用的工作区、成员声明和工具链固定信息取摘要，
// 即使锁文件未更新也能识别清单变化。
// 只纳入选定配置，环境继承另行跟踪，避免无关配置的编辑令所有环境过期。
func WorkspaceDigest(root, profile string) (string, error) {
	m, err := model.LoadManifest(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return "", err
	}
	if len(pins.Entries) != 0 {
		data, err := pins.Encode()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:", model.ToolchainFile, len(data))
		h.Write(data)
	}
	for _, dir := range append([]string{"."}, m.Workspace.Members...) {
		item := m
		if dir != "." {
			item, err = model.LoadManifest(filepath.Join(root, filepath.FromSlash(dir)))
			if err != nil {
				return "", err
			}
		}
		item.Environments = nil
		item.Profiles = map[string]model.Profile{profile: item.Profiles[profile]}
		data, err := toml.Marshal(item)
		if err != nil {
			return "", err
		}
		// 同时写入目录和序列化内容的字节数，避免不同成员边界产生相同的拼接结果。
		fmt.Fprintf(h, "%d:%s%d:", len(dir), dir, len(data))
		h.Write(data)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// lockMatches 比较锁文件与环境记录的摘要。只有原来就没有记录摘要时，锁文件缺失才算一致。
func lockMatches(file, expected string) bool {
	f, err := os.Open(file)
	if err != nil {
		return expected == "" && errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return fmt.Sprintf("%x", h.Sum(nil)) == expected
}

// StaleReasons 列出命名环境、工作区或锁文件的变化。项目已移走时允许保留只读快照，
// 项目仍存在时则检查现有声明是否与环境匹配。
func StaleReasons(root string, m Metadata) []string {
	var result []string
	lock := filepath.Join(root, "cpx-env.lock")
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		if _, err := os.Stat(filepath.Join(project, "kaede.toml")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		lock = filepath.Join(project, "kaede.lock")
		if m.Environment != "" {
			declaration, err := model.LoadManifest(project)
			if err != nil {
				return []string{"manifest-invalid"}
			}
			value, err := declaration.EnvironmentDigest(m.Environment, m.Profile)
			if err != nil || value != m.EnvironmentSHA256 {
				result = append(result, "environment-changed")
			}
		}
		if m.WorkspaceSHA256 != "" {
			value, err := WorkspaceDigest(project, m.Profile)
			if err != nil || value != m.WorkspaceSHA256 {
				result = append(result, "workspace-changed")
			}
		}
	}
	if !lockMatches(lock, m.LockSHA256) {
		result = append(result, "lock-changed")
	}
	return result
}

// RequireCurrent 在启动工具前检查组件来源撤销策略和环境过期状态。旧环境即使没有代次，
// 也必须先经过撤销检查。
func RequireCurrent(root string, m Metadata) error {
	policy, err := model.LoadRevocations()
	if err != nil {
		return err
	}
	if len(policy) != 0 {
		index, err := LoadInstallation(root, m)
		if err != nil {
			return err
		}
		for _, component := range index.Components {
			if component.Origin == "" {
				return fmt.Errorf("ENV_STALE: 无法核验旧环境组件来源，请运行 kaede env repair --verify")
			}
			if err := policy.Check(component.Origin); err != nil {
				return err
			}
		}
	}
	if m.Generation == "" {
		return nil
	}
	if reasons := StaleReasons(root, m); len(reasons) != 0 {
		return fmt.Errorf("ENV_STALE: %s (%s)，请运行 kaede env repair --verify", root, strings.Join(reasons, ", "))
	}
	return nil
}
