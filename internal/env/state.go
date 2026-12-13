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

	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

type Entry struct {
	Path      string    `json:"path"`
	Kind      string    `json:"kind"`
	Target    string    `json:"target"`
	Profile   string    `json:"profile"`
	Toolchain string    `json:"toolchain"`
	Variants  []string  `json:"variants,omitempty"`
	Updated   time.Time `json:"updated"`
}

func hasEnvironment(root string) bool {
	ok, _ := exists(filepath.Join(root, envshim.MetadataFile))
	return ok
}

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

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) || os.PathSeparator == '\\' && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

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

func List(ctx context.Context, cache string, keepExpired bool) ([]Entry, error) {
	return registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool {
			return !filepath.IsAbs(e.Path) || !hasEnvironment(e.Path)
		})
		return entries, len(entries) != old && !keepExpired
	})
}

func unregister(ctx context.Context, cache, root string) error {
	_, err := registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return samePath(e.Path, root) })
		return entries, len(entries) != old
	})
	return err
}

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

type Info struct {
	envshim.Metadata
	Path            string   `json:"path"`
	Components      int      `json:"components"`
	ToolchainStatus string   `json:"toolchain_status"`
	ProjectStatus   string   `json:"project_status"`
	StaleReasons    []string `json:"stale_reasons,omitempty"`
	Stale           bool     `json:"stale"`
}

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
	if m.Target == model.WASITarget || m.Target == model.MSVCTarget {
		bundle = toolchain.DigestForTarget(m.Target)
	}
	if info.ToolchainStatus == "存在" && bundle != "" && m.Toolchain.Digest != bundle {
		info.ToolchainStatus = "可升级"
	}
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		if found, _ := exists(filepath.Join(project, "cpx.toml")); !found {
			info.ProjectStatus = "未找到（只读）"
			return info, nil
		}
		info.ProjectStatus = "存在"
	}
	info.StaleReasons = envshim.StaleReasons(root, m)
	info.Stale = len(info.StaleReasons) > 0
	return info, nil
}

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
	if err := writeChanged(filepath.Join(dir, "cpx.toml"), manifest); err != nil {
		return "", err
	}
	lock, err := os.ReadFile(filepath.Join(tx.Root, "cpx-env.lock"))
	dest := filepath.Join(dir, "cpx.lock")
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
