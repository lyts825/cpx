package wasirun

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/experimental/sysfs"
)

// Grants 表示用户显式授予的资源。环境变量只给名称，目录使用应用内名称和宿主路径的映射。
type Grants struct {
	Env    []string
	Read   []string
	Write  []string
	Manage []string
}

// Policy 在命令行授权之外限定可用能力和线程数。
// MaxThreads 为 nil 表示策略未额外限制线程数。
type Policy struct {
	Format     int          `json:"format"`
	Allow      Capabilities `json:"allow"`
	MaxThreads *int         `json:"max_threads,omitempty"`
}

// mount 记录目录在应用内的名称和宿主路径。manage 同时包含写入权限，
// 普通 write 不授予目录管理能力。
type mount struct {
	name, dir     string
	write, manage bool
}

// access 先保存本次授权通过的名称和路径，配置模块时再打开目录。
// roots 与 dirs 按挂载顺序对应。
type access struct {
	env        []string
	dirs       []mount
	roots      []*os.Root
	maxThreads int
}

// close 释放成功打开的目录根句柄，即使后续某个挂载失败也能清理先前的资源。
func (a *access) close() {
	for _, root := range a.roots {
		_ = root.Close()
	}
}

// authorize 取应用声明、用户授权和可选策略的交集。裸模块没有资源声明，
// 不能凭命令行参数直接取得宿主资源。
func authorize(m *Manifest, g Grants, policyFile string) (access, error) {
	var a access
	var p Permissions
	if m != nil {
		p = m.Permissions
	}
	var policy Policy
	if policyFile != "" {
		if err := decode(policyFile, &policy); err != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: policy: %w", err)
		}
		if policy.MaxThreads != nil {
			a.maxThreads = *policy.MaxThreads
			if a.maxThreads < 1 || a.maxThreads > MaxThreads {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: max_threads must be between 1 and %d", MaxThreads)
			}
		}
		if policy.Format != 1 || (Permissions{Required: policy.Allow}).Validate() != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: invalid policy %s", policyFile)
		}
	}
	// seen 用来拒绝重复参数，granted 只记录通过策略且资源可用的授权。
	// 二者按权限类别和名称共同索引。
	seen, granted := map[string]bool{}, map[string]bool{}
	for _, rule := range []struct {
		kind                             string
		required, optional, grant, allow []string
	}{
		{"env", p.Required.Env, p.Optional.Env, g.Env, policy.Allow.Env},
		{"read", p.Required.Read, p.Optional.Read, g.Read, policy.Allow.Read},
		{"write", p.Required.Write, p.Optional.Write, g.Write, policy.Allow.Write},
		{"manage", p.Required.Manage, p.Optional.Manage, g.Manage, policy.Allow.Manage},
	} {
		for _, item := range rule.grant {
			slot, dir, assigned := strings.Cut(item, "=")
			if rule.kind == "env" && assigned || rule.kind != "env" && (!assigned || dir == "") {
				return a, fmt.Errorf("USAGE: invalid %s permission %q", rule.kind, item)
			}
			key := rule.kind + ":" + slot
			if seen[key] {
				return a, fmt.Errorf("USAGE: duplicate permission %s", key)
			}
			seen[key] = true
			if !slices.Contains(rule.required, slot) && !slices.Contains(rule.optional, slot) {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: application did not request %s", key)
			}
			// 策略排除的项目和宿主未设置的变量都视为未授予。等本类授权处理完再统一检查必需项。
			if policyFile != "" && !slices.Contains(rule.allow, slot) {
				continue
			}
			if rule.kind == "env" {
				if _, exists := os.LookupEnv(slot); !exists {
					continue
				}
				a.env = append(a.env, slot)
			} else {
				a.dirs = append(a.dirs, mount{
					name: slot, dir: dir,
					write: rule.kind == "write" || rule.kind == "manage", manage: rule.kind == "manage",
				})
			}
			granted[key] = true
		}
		for _, slot := range rule.required {
			if !granted[rule.kind+":"+slot] {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: required %s:%s was not granted", rule.kind, slot)
			}
		}
	}
	return a, nil
}

// configure 只注入获准的变量，并为每个挂载点打开独立的 os.Root。
// 目录操作由 rootFS 根据对应的写入和管理权限裁决。
func (a *access) configure(config wazero.ModuleConfig) (wazero.ModuleConfig, error) {
	for _, key := range a.env {
		config = config.WithEnv(key, os.Getenv(key))
	}
	files := wazero.NewFSConfig()
	for _, entry := range a.dirs {
		root, err := os.OpenRoot(entry.dir)
		if err != nil {
			return nil, fmt.Errorf("WASI_PERMISSION_DENIED: %s: %w", entry.name, err)
		}
		a.roots = append(a.roots, root)
		fsys := &rootFS{root: root, writable: entry.write, managed: entry.manage}
		files = files.(sysfs.FSConfig).WithSysFSMount(fsys, "/"+entry.name)
	}
	return config.WithFSConfig(files), nil
}

// batchInput 最多抽查首个只读挂载点中的八项元数据，用常规文件的总大小估计是否值得编译。
// 单独打开目录以保留应用读取位置，不读文件内容、不跟随链接、不递归。
// 元数据缺失只影响自动选择引擎。
func (a *access) batchInput(ctx context.Context) bool {
	const threshold = 32 << 10
	for i, root := range a.roots {
		if a.dirs[i].write {
			continue
		}
		dir, err := root.Open(".")
		if err != nil {
			return false
		}
		names, _ := dir.Readdirnames(8)
		_ = dir.Close()
		var size int64
		for _, name := range names {
			if ctx.Err() != nil {
				return false
			}
			info, err := root.Lstat(name)
			if err == nil && info.Mode().IsRegular() {
				size += info.Size()
				if size >= threshold {
					return true
				}
			}
		}
		break
	}
	return false
}
