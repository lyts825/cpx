package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// Entry 保存环境注册表条目，记录目录、平台、工具链和被该环境引用的组件构建身份。
type Entry struct {
	Path      string    `json:"path"`
	Kind      string    `json:"kind"`
	Target    string    `json:"target"`
	Profile   string    `json:"profile"`
	Toolchain string    `json:"toolchain"`
	Variants  []string  `json:"variants,omitempty"`
	Updated   time.Time `json:"updated"`
}

// hasEnvironment 通过元数据文件是否存在快速筛选注册表记录，不在此处做完整的内容校验。
func hasEnvironment(root string) bool {
	ok, _ := exists(filepath.Join(root, envshim.MetadataFile))
	return ok
}

// registry 对环境注册表的读、改、写全过程持独占锁。只在编辑回调确认内容变化时写回。
func registry(ctx context.Context, cache string, create bool, edit func([]Entry) ([]Entry, bool)) ([]Entry, error) {
	dir := filepath.Join(cache, "envs")
	file := filepath.Join(dir, "registry.json")
	if !create {
		if found, err := exists(file); err != nil || !found {
			return []Entry{}, err
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(dir, "registry.lock"), platform.ExclusiveLease)
	if err != nil {
		return nil, err
	}
	defer release()
	body, err := os.ReadFile(file)
	entries := []Entry{}
	if err == nil {
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("ENV_CORRUPT: 注册表 %s: %w", file, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries, changed := edit(entries)
	if changed {
		data, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := platform.WriteFile(file, append(data, '\n'), 0o644); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// samePath 清理路径后按宿主文件名规则比较，Windows 上忽略大小写差异。
func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) || os.PathSeparator == '\\' && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// Register 按环境路径替换旧登记，稳定排序组件构建标识和环境列表，保留更新时间。
func Register(ctx context.Context, cache, root string, m envshim.Metadata, components ...envshim.Component) error {
	var builds []string
	for _, c := range components {
		if c.BuildID != "" {
			builds = append(builds, c.BuildID)
		}
	}
	slices.Sort(builds)
	_, err := registry(ctx, cache, true, func(entries []Entry) ([]Entry, bool) {
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return samePath(e.Path, root) })
		entries = append(entries, Entry{Path: root, Kind: m.Kind, Target: m.Target, Profile: m.Profile, Toolchain: m.Toolchain.Digest, Variants: builds, Updated: time.Now().UTC()})
		slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
		return entries, true
	})
	return err
}

// List 只返回仍有元数据的绝对路径记录。keepExpired 控制是否保留磁盘上的失效条目，
// 不改变返回结果。
func List(ctx context.Context, cache string, keepExpired bool) ([]Entry, error) {
	return registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool {
			return !filepath.IsAbs(e.Path) || !hasEnvironment(e.Path)
		})
		return entries, len(entries) != old && !keepExpired
	})
}

// unregister 仅移除匹配路径的登记，不存在时不创建注册表，也不重写已有内容。
func unregister(ctx context.Context, cache, root string) error {
	_, err := registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return samePath(e.Path, root) })
		return entries, len(entries) != old
	})
	return err
}

// Clean 独占并重新读取项目环境，在确认整个目录的归属后删除并注销。
// 独立环境及其可编辑状态会保留。
func Clean(ctx context.Context, root string) error {
	m, err := envshim.LoadMetadata(root)
	if strings.HasPrefix(fmt.Sprint(err), "ENV_NOT_FOUND:") {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := Begin(root)
	if err != nil {
		return err
	}
	defer tx.Close()
	m, err = envshim.LoadMetadata(root)
	if err != nil {
		return err
	}
	if m.Kind != "project" {
		return fmt.Errorf("ENV_UNOWNED: 保留独立环境及其清单 %s", root)
	}
	if err := checkOwnership(ctx, root, "", m, envshim.Metadata{}); err != nil {
		return err
	}
	if err := tx.unlockFile(); err != nil {
		return err
	}
	if err := platform.RemoveAll(root); err != nil {
		return fmt.Errorf("ENV_BUSY: %s: %w", root, err)
	}
	return unregister(ctx, m.Toolchain.CacheDir, root)
}

// PruneEphemeral 筛选早于截止时间的受管临时环境。预演只计数，
// 实际删除前取得租约并再次核对归属。
func PruneEphemeral(cache string, cutoff time.Time, dry bool) (int, error) {
	base := filepath.Join(cache, "envs")
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		key, ok := strings.CutPrefix(e.Name(), "ephemeral-")
		if !e.IsDir() || !ok || len(key) != 16 || strings.Trim(key, "0123456789abcdef") != "" {
			continue
		}
		dir := filepath.Join(base, e.Name())
		info, err := os.Stat(filepath.Join(dir, envshim.MetadataFile))
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		m, err := envshim.LoadMetadata(dir)
		if err != nil || m.Kind != "ephemeral" {
			continue
		}
		if err := checkOwnership(context.Background(), dir, "", m, envshim.Metadata{}); err != nil {
			if strings.HasPrefix(err.Error(), "ENV_UNOWNED:") {
				continue
			}
			return count, err
		}
		if !dry {
			tx, err := Begin(dir)
			if err != nil {
				return count, err
			}
			err = checkOwnership(context.Background(), dir, "", m, envshim.Metadata{})
			if err == nil {
				err = tx.unlockFile()
			}
			if err == nil {
				err = platform.RemoveAll(dir)
			}
			err = errors.Join(err, tx.Close())
			if err != nil {
				return count, err
			}
		}
		count++
	}
	return count, nil
}

// Info 汇总环境身份、组件数量、工具链可用性和项目状态，另列需要重新同步的原因。
type Info struct {
	envshim.Metadata
	Path            string   `json:"path"`
	Components      int      `json:"components"`
	ToolchainStatus string   `json:"toolchain_status"`
	ProjectStatus   string   `json:"project_status"`
	StaleReasons    []string `json:"stale_reasons,omitempty"`
	Stale           bool     `json:"stale"`
}

// Inspect 核验元数据和组件索引，查看当前工具文件及项目清单。项目已移走时保留只读环境信息。
func Inspect(root, bundle string) (Info, error) {
	m, err := envshim.LoadMetadata(root)
	if err != nil {
		return Info{}, err
	}
	installation, err := envshim.LoadInstallation(root, m)
	if err != nil {
		return Info{}, err
	}
	info := Info{Metadata: m, Path: root, Components: len(installation.Components), ToolchainStatus: "存在"}
	for _, tool := range []envshim.Tool{m.Toolchain.CC, m.Toolchain.CXX, m.Toolchain.AR, m.Toolchain.Linker} {
		file, err := os.Stat(filepath.Join(m.ToolRoot(), filepath.FromSlash(tool.Path)))
		if err != nil || !file.Mode().IsRegular() || file.Size() <= 0 {
			info.ToolchainStatus = "缺失"
			break
		}
	}
	if model.IsWASI(m.Target) || m.Target == model.MSVCTarget {
		bundle = toolchain.DigestForTarget(m.Target)
	}
	if info.ToolchainStatus == "存在" && bundle != "" && m.Toolchain.Digest != bundle {
		info.ToolchainStatus = "可升级"
	}
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		if found, _ := exists(filepath.Join(project, "kaede.toml")); !found {
			info.ProjectStatus = "未找到（只读）"
			return info, nil
		}
		info.ProjectStatus = "存在"
	}
	info.StaleReasons = envshim.StaleReasons(root, m)
	info.Stale = len(info.StaleReasons) > 0
	return info, nil
}

// PrepareState 将独立环境的外部清单和锁映射到内部求解目录。初次创建提供缺省清单，
// 外层锁已删除时同步移除旧副本。
func (tx Transaction) PrepareState(target, name string) (string, error) {
	dir := filepath.Join(tx.Root, ".cpx-state")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if _, err := platform.DirectoryExists(dir); err != nil {
		return "", err
	}
	manifest, err := os.ReadFile(filepath.Join(tx.Root, "cpx-env.toml"))
	if errors.Is(err, os.ErrNotExist) {
		manifest = []byte(fmt.Sprintf("format = 1\n[workspace]\nresolve-targets = [{ target = %q }]\n[package]\nname = %q\nversion = \"0.1.0\"\nedition = \"c++20\"\n[dependencies]\n[[targets]]\nname = %q\nkind = \"header-only\"\n", target, name, name))
	} else if err != nil {
		return "", err
	}
	if err := writeChanged(filepath.Join(dir, "kaede.toml"), manifest); err != nil {
		return "", err
	}
	lock, err := os.ReadFile(filepath.Join(tx.Root, "cpx-env.lock"))
	dest := filepath.Join(dir, "kaede.lock")
	if errors.Is(err, os.ErrNotExist) {
		if err := platform.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if err := writeChanged(dest, lock); err != nil {
		return "", err
	}
	return dir, nil
}

// StateFiles 读取求解目录中的两份状态文件，按独立环境使用的外部文件名返回，
// 供事务一起发布。
func StateFiles(dir string) (map[string][]byte, error) {
	state := make(map[string][]byte)
	for _, ext := range []string{"toml", "lock"} {
		data, err := os.ReadFile(filepath.Join(dir, "cpx."+ext))
		if err != nil {
			return nil, err
		}
		state["cpx-env."+ext] = data
	}
	return state, nil
}

// writeChanged 只在内容摘要变化或目标不存在时写入文件，避免无关修改时间导致环境过期。
func writeChanged(name string, data []byte) error {
	before, err := os.ReadFile(name)
	if err == nil && envshim.Digest(before) == envshim.Digest(data) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return platform.WriteFile(name, data, 0o644)
}

// SyncState 将求解结果写回独立环境。先保留旧清单，
// 若第二步写锁失败则回滚清单并报告两步错误。
func (tx Transaction) SyncState(dir string) error {
	state, err := StateFiles(dir)
	if err != nil {
		return err
	}
	manifest := filepath.Join(tx.Root, "cpx-env.toml")
	previous, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	if err := writeChanged(manifest, state["cpx-env.toml"]); err != nil {
		return err
	}
	if err := writeChanged(filepath.Join(tx.Root, "cpx-env.lock"), state["cpx-env.lock"]); err != nil {
		return errors.Join(err, writeChanged(manifest, previous))
	}
	return nil
}
