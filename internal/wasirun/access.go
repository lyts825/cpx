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

type Grants struct {
	Env    []string
	Read   []string
	Write  []string
	Manage []string
}

type Policy struct {
	Format     int          `json:"format"`
	Allow      Capabilities `json:"allow"`
	MaxThreads *int         `json:"max_threads,omitempty"`
}

type mount struct {
	name, dir     string
	write, manage bool
}

type access struct {
	env        []string
	dirs       []mount
	roots      []*os.Root
	maxThreads int
}

func (a *access) close() {
	for _, root := range a.roots {
		_ = root.Close()
	}
}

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

// Inspect metadata of up to eight entries in the first granted read-only
// mount. Never read files, follow links, recurse or change guest directory
// offsets. Missing metadata only changes the automatic execution preference.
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
