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
	"runtime"
	"slices"
	"strings"
	"time"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/resolve"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
)

// compilerBinding 保存一个工程在本机选择的编译器组合及当时验证的工具链摘要。
// 后续按该摘要判断绑定是否仍然适用。
type compilerBinding struct {
	Format   int                 `json:"format"`
	Project  string              `json:"project"`
	Compiler toolchain.Candidate `json:"compiler"`
	Digest   string              `json:"toolchain_digest"`
	Version  string              `json:"version,omitempty"`
}

// compilerBindingPath 以规范化工程根和宿主平台为键，把编译器选择保存在用户配置目录中，
// 避免检出的工程仅凭自带的 .cpx 文件指定要执行的本机程序。
func compilerBindingPath(root string) (string, string, error) {
	project, err := platform.CanonicalPath(root)
	if err != nil {
		return "", "", err
	}
	if runtime.GOOS == "windows" {
		project = strings.ToLower(project)
	}
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return project, "", nil
	}
	key := sha256.Sum256([]byte(toolchain.HostTarget() + "\x00" + project))
	return project, filepath.Join(config, "kaede", "compilers", fmt.Sprintf("%x.json", key)), nil
}

// readCompilerBinding 限量读取绑定记录并检查文件类型、格式与工程归属。缺失表示没有绑定，
// 已有但无效的记录必须显式报告过期。
func readCompilerBinding(project, file string) (*compilerBinding, error) {
	if file == "" {
		return nil, nil
	}
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("COMPILER_BINDING_STALE: 编译器绑定必须是普通文件 %q", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil, err
	}
	var b compilerBinding
	if len(data) > 65536 || json.Unmarshal(data, &b) != nil || b.Format != 1 || b.Project != project || b.Compiler.ID == "" || len(b.Digest) != 64 {
		return nil, fmt.Errorf("COMPILER_BINDING_STALE: 本机编译器绑定记录无效，请运行 kaede compiler bind 或 kaede compiler unbind")
	}
	return &b, nil
}

// localCompilerCommand 处理本机编译器的列举、查询、绑定与解绑。列举阶段只发现候选，
// 绑定时才打开快照并执行自检。
func localCompilerCommand(ctx context.Context, name string, o options, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) > 1 || name != "bind" && len(o.positional) > 0 {
		return usageError("compiler %s 参数过多", name)
	}
	entry, err := compilerProject(o)
	if err != nil {
		return err
	}
	root := entry.source
	project, path, err := compilerBindingPath(root)
	if err != nil {
		return err
	}
	target := o.values["target"]
	if name != "info" && target != "" && (!canBuildHere(target) || model.IsWASI(target) || toolchain.IsCross(target)) {
		return usageError("本机编译器不支持目标 %q", target)
	}
	asJSON := o.values["json"] != ""
	if name == "list" {
		found, err := toolchain.Discover(ctx, root)
		if err != nil {
			return err
		}
		filtered := make([]toolchain.Candidate, 0, len(found))
		for _, c := range found {
			if target == "" || c.Target == target {
				filtered = append(filtered, c)
			}
		}
		if asJSON {
			return writeJSON(out, map[string]any{"compilers": filtered, "host": toolchain.HostTarget()})
		}
		if len(filtered) == 0 {
			_, err = fmt.Fprintln(out, "未找到完整的本机 C/C++ 编译器组合。可使用默认工具链。")
			return err
		}
		for _, c := range filtered {
			if _, err = fmt.Fprintf(out, "%s  %s\n  C    %s\n  C++  %s\n  AR   %s\n  LD   %s\n", c.ID, c.Target, c.CC, c.CXX, c.AR, c.Linker); err != nil {
				return err
			}
		}
		return nil
	}
	var binding *compilerBinding
	switch name {
	case "info":
		binding, err = readCompilerBinding(project, path)
		if err != nil {
			return err
		}
		if err := o.selectEnvironment(entry.root); err != nil {
			return err
		}
		return compilerInfo(root, binding, o, out)
	case "unbind":
		if path != "" {
			if err = platform.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	case "bind":
		if path == "" {
			return fmt.Errorf("无法定位用户配置目录，请使用 --compiler 仅为本次构建选择编译器")
		}
		if entry.mode == model.BuildSystemCMakeExternal {
			return usageError("外部 CMake 环境使用默认工具链，本机编译器可用于 cpx 或 cmake-native 工程")
		}
		if err := o.selectEnvironment(entry.root); err != nil {
			return err
		}
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, release)
		selector := "auto"
		if len(o.positional) > 0 {
			selector = o.positional[0]
		}
		t, err := probeLocalCompiler(ctx, root, cache, selector, o.values["target"], o, errOut)
		if err != nil {
			return err
		}
		// 只有通过自检的候选才可持久化。先释放本轮打开的工具链，再将路径、版本和摘要写入用户配置。
		binding = &compilerBinding{Format: 1, Project: project, Compiler: *t.Local, Digest: t.ID, Version: t.Version}
		if err := t.Close(); err != nil {
			return err
		}
		data, err := json.MarshalIndent(binding, "", "  ")
		if err != nil {
			return err
		}
		if err := platform.WriteFile(path, append(data, '\n'), 0600); err != nil {
			return err
		}
	}
	if asJSON {
		return writeJSON(out, map[string]any{"project": root, "bound": binding != nil, "binding": binding})
	}
	if o.values["quiet"] != "" {
		return nil
	}
	if binding == nil {
		_, err = fmt.Fprintln(out, "当前工程使用默认工具链")
		return err
	}
	c := binding.Compiler
	_, err = fmt.Fprintf(out, "当前工程绑定 %s（%s）\nC 编译器 %s\nC++ 编译器 %s\n工具链摘要 %s\n", c.ID, c.Target, c.CC, c.CXX, binding.Digest)
	return err
}

// probeLocalCompiler 按绝对路径、候选编号、编译器系列或自动规则筛选本机组合。
// 依次限时试编译，返回首个成功实例，由调用方负责关闭。
func probeLocalCompiler(ctx context.Context, root, cache, selector, target string, o options, errOut io.Writer) (*toolchain.Tools, error) {
	if selector == "" {
		return nil, usageError("编译器选择不能为空")
	}
	profile, err := o.localProfile(root)
	if err != nil {
		return nil, err
	}
	var candidates []toolchain.Candidate
	if filepath.IsAbs(selector) {
		candidates, err = toolchain.DiscoverAt(ctx, root, filepath.Clean(selector))
	} else {
		candidates, err = toolchain.Discover(ctx, root)
		candidates = slices.DeleteFunc(candidates, func(c toolchain.Candidate) bool {
			return selector != "auto" && selector != c.ID && selector != c.Family && !(selector == "clang" && c.Family == "clang-msvc")
		})
	}
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, c := range candidates {
		if target != "" && c.Target != target {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if o.showProgress() {
			fmt.Fprintf(errOut, "检查本机 %s（%s）\n", c.Family, c.CC)
		}
		// 每个候选单独限时，单个驱动无响应时仍可尝试后续候选。调用方取消或工具链不可信则停止尝试。
		trial, cancel := context.WithTimeout(ctx, 2*time.Minute)
		t, err := toolchain.OpenLocalSnapshot(trial, cache, root, c, o.repairSnapshot)
		if err == nil {
			_, err = o.checkCompiler(trial, cache, t, profile, true, errOut)
		}
		cancel()
		if err == nil {
			return t, nil
		}
		if t != nil {
			err = errors.Join(err, t.Close())
		}
		failures = append(failures, fmt.Errorf("%s (%s): %w", c.ID, c.CC, err))
		if errors.Is(err, toolchain.ErrUntrusted) || ctx.Err() != nil {
			return nil, err
		}
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("COMPILER_CHECK_FAILED: 未找到通过编译和链接自检的本机工具链\n%w", errors.Join(failures...))
	}
	return nil, withHint(fmt.Errorf("TOOLCHAIN_MISSING: 未找到本机编译器 %q（%s）", selector, cmp.Or(target, "当前主机")), "用 kaede compiler list 查看候选，或用 --compiler default 恢复默认选择")
}

// selectLocalCompiler 在目标解析前应用本次选择或本机工程绑定。
// 显式目标和命名环境确定的 ABI 不会被不相关的本机绑定改写。
func (o *options) selectLocalCompiler(ctx context.Context, root string, opt *resolve.Options, errOut io.Writer) error {
	defer timings.Start(ctx, timings.Toolchain)()
	if o.checkedCompiler != nil {
		return nil
	}
	root = cmp.Or(o.compilerRoot, root)
	selector, target := o.values["compiler"], o.values["target"]
	// 显式要求默认工具链时忽略持久化绑定。交叉目标与 WASI 也走各自的工具链选择流程。
	if selector == "default" || selector == "bundled" {
		return nil
	}
	if toolchain.IsCross(target) {
		if selector != "" {
			return usageError("交叉编译请使用目标工具链，不能选择本机编译器")
		}
		return nil
	}
	if model.IsWASI(target) {
		if selector != "" {
			return usageError("WASI 目标使用 WASI SDK，不能选择本机编译器")
		}
		return nil
	}
	var t *toolchain.Tools
	var err error
	if selector != "" {
		t, err = probeLocalCompiler(ctx, root, opt.CacheDir, selector, target, *o, errOut)
		if err != nil {
			return err
		}
	} else {
		project, file, err := compilerBindingPath(root)
		if err != nil {
			return err
		}
		binding, err := readCompilerBinding(project, file)
		if err != nil {
			return err
		}
		if binding == nil || target != "" && binding.Compiler.Target != target {
			return nil
		}
		// 从绑定的候选重新打开工具链快照，核对当前摘要。发生变动时要求重新绑定，
		// 避免悄悄切换编译器。
		t, err = toolchain.OpenLocalSnapshot(ctx, opt.CacheDir, root, binding.Compiler, o.repairSnapshot)
		if err == nil && t.ID != binding.Digest {
			err = errors.Join(errors.New("工具链摘要已变化"), t.Close())
		}
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) || ctx.Err() != nil {
				return err
			}
			return withHint(fmt.Errorf("COMPILER_BINDING_STALE: %s: %w", binding.Compiler.CC, err), "用 kaede compiler bind 重新检查并绑定，或用 kaede compiler unbind 解除绑定")
		}
		if t.Version == "" {
			t.Version = binding.Version
		}
		if o.values["verify-toolchain"] != "" {
			profile, err := o.localProfile(root)
			if err != nil {
				return errors.Join(err, t.Close())
			}
			if _, err := o.checkCompiler(ctx, opt.CacheDir, t, profile, true, errOut); err != nil {
				return phase("COMPILER_CHECK_FAILED", errors.Join(err, t.Close()))
			}
		}
	}
	// 将工具链实际支持的目标传给解析器，同时记录本次是否已经试编译，
	// 供配置流程判断是否仍需自检。
	opt.Target = t.Target
	opt.LocalMSVC = t.Target == model.MSVCTarget
	o.checkedCompiler = t
	o.compilerProbed = selector != "" || o.values["verify-toolchain"] != ""
	if o.values["verbose"] != "" && o.values["json"] == "" {
		fmt.Fprintf(errOut, "本机编译器 %s  %s\n", t.Local.ID, t.Local.CXX)
	}
	return nil
}
