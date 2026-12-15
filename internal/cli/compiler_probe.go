package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"cpx/internal/build"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
	"cpx/internal/version"
)

func (o options) localProfile(root string) (model.Profile, error) {
	if o.probeProfile != nil {
		return *o.probeProfile, nil
	}
	return compilerProfile(root, o.values["profile"], o.values["workspace-package"])
}

func compilerProfile(root, name, member string) (model.Profile, error) {
	name = cmp.Or(name, "debug")
	if root == "" {
		return model.EffectiveProfile(name, nil)
	}
	if _, err := os.Stat(filepath.Join(root, "cpx.toml")); errors.Is(err, os.ErrNotExist) {
		return model.EffectiveProfile(name, nil)
	}
	m, err := model.LoadManifest(root)
	if err != nil {
		return model.Profile{}, phase("MANIFEST_INVALID", err)
	}
	if member != "" && m.Package.Name != member {
		for _, path := range m.Workspace.Members {
			child, err := model.LoadManifest(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				return model.Profile{}, phase("MANIFEST_INVALID", err)
			}
			if child.Package.Name == member {
				return model.EffectiveWorkspaceProfile(name, m.Profiles, child.Profiles)
			}
		}
		return model.Profile{}, usageError("工作区没有成员 %q", member)
	}
	return model.EffectiveProfile(name, m.Profiles)
}

// Bind the successful probe to the installed generation, driver arguments,
// target ABI, effective project profile and probe implementation. A cache
// record is only considered after the toolchain passed its own verification.
func probeKey(t *toolchain.Tools, p model.Profile) (string, error) {
	var generation int64
	if t.LeasedRelease() {
		stamp, err := os.Stat(filepath.Join(t.Root, ".cpx-lease-v1"))
		if err != nil {
			return "", err
		}
		generation = stamp.ModTime().UnixNano()
	}
	data, err := json.Marshal([]any{"cpx-compiler-probe/v2", version.String(), generation, t, p.Name, p})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (o options) checkCompiler(ctx context.Context, cache string, t *toolchain.Tools, p model.Profile, force bool, errOut io.Writer) (bool, error) {
	run := func() error {
		if o.showProgress() {
			fmt.Fprintf(errOut, "检查 %s 工具链的 C/C++ 编译和链接（%s）\n", t.Flavor, t.Target)
		}
		return build.CheckCompiler(ctx, cache, t, p)
	}
	// Host header and library searches extend beyond the hashed driver pair.
	if t.HostGNU() {
		return false, run()
	}
	key, err := probeKey(t, p)
	if err != nil {
		return false, err
	}
	dir := filepath.Join(cache, "tool-tmp", "compiler-checks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	file := filepath.Join(dir, key)
	release, err := platform.LeaseFile(ctx, file+".lock", platform.ExclusiveLease)
	if err != nil {
		return false, err
	}
	defer release()
	want := key + "\n"
	if info, err := os.Lstat(file); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("CACHE_FAILED: 无效的编译器自检记录 %s", file)
		}
		if !force && info.Size() == int64(len(want)) {
			if data, err := os.ReadFile(file); err == nil && string(data) == want {
				return true, nil
			}
		}
		// A failed forced check must never leave the old success reusable.
		if err := platform.Remove(file); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := run(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, platform.WriteFile(file, []byte(want), 0600)
}
