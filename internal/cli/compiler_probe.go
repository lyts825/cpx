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

	"kaede/internal/build"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
	"kaede/internal/version"
)

// localProfile 优先使用命令入口已计算的自检配置，普通构建则从当前工程和成员重新选择。
func (o options) localProfile(root string) (model.Profile, error) {
	if o.probeProfile != nil {
		return *o.probeProfile, nil
	}
	return compilerProfile(root, o.values["profile"], o.values["workspace-package"])
}

// compilerProfile 读取编译器自检所用的有效配置。工作区成员合并根与自身的配置，
// 没有工程清单时按内置配置处理。
func compilerProfile(root, name, member string) (model.Profile, error) {
	name = cmp.Or(name, "debug")
	if root == "" {
		return model.EffectiveProfile(name, nil)
	}
	if _, err := os.Stat(filepath.Join(root, "kaede.toml")); errors.Is(err, os.ErrNotExist) {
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

// probeKey 将成功的自检关联到安装代次、驱动参数、目标 ABI、有效工程配置和探测实现版本。
// 只有工具链自身已通过校验，才可考虑复用这份记录。
func probeKey(t *toolchain.Tools, p model.Profile) (string, error) {
	var generation int64
	// 重新安装相同内容也可能改变安装代次。对持有发行版租约的工具链，将租约标记时间纳入自检键。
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

// checkCompiler 串行核对同一身份下的编译与链接自检记录。返回值表示是否命中已有成功记录，
// 本轮实际执行成功也返回 false。
func (o options) checkCompiler(ctx context.Context, cache string, t *toolchain.Tools, p model.Profile, force bool, errOut io.Writer) (bool, error) {
	run := func() error {
		if o.showProgress() {
			fmt.Fprintf(errOut, "检查 %s 工具链的 C/C++ 编译和链接（%s）\n", t.Flavor, t.Target)
		}
		return build.CheckCompiler(ctx, cache, t, p)
	}
	// 本机 GNU 驱动还会从自身摘要未覆盖的宿主目录搜索头文件和库，每次都必须重新试编译。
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
		// 强制检查前先清除原成功记录，防止本次检查失败后下一次仍复用旧结论。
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
