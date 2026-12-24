package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// writeCompilerPin 在工程独占租约内只替换当前宿主与指定目标的一项约束。
// 传入 nil 表示移除，其他宿主和目标的记录保持不变。
func writeCompilerPin(ctx context.Context, root, target string, pin *model.ToolchainPin) (resultErr error) {
	work := filepath.Join(root, ".kaede", "compiler")
	if err := makeCompilerDirectory(root, work); err != nil {
		return err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(work, "pins.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return err
	}
	current := pins.ForTarget(target)
	if current == nil && pin == nil || current != nil && pin != nil && *current == *pin {
		return nil
	}
	pins.Entries = slices.DeleteFunc(pins.Entries, func(p model.ToolchainPin) bool {
		return p.Host == model.HostTarget() && p.Target == target
	})
	if pin != nil {
		pins.Entries = append(pins.Entries, *pin)
	}
	path := filepath.Join(root, model.ToolchainFile)
	// 最后一项移除后删除约束文件，仍有条目时按宿主和目标排序，避免写入顺序造成额外版本差异。
	if len(pins.Entries) == 0 {
		return platform.Remove(path)
	}
	slices.SortFunc(pins.Entries, func(a, b model.ToolchainPin) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Target, b.Target))
	})
	data, err := pins.Encode()
	if err != nil {
		return phase("CONFIG_INVALID", err)
	}
	return platform.WriteFile(path, data, 0644)
}

// unpinCompiler 解除约束无需重新打开已删除的 SDK。没有显式目标时优先采用本机绑定的目标，
// 否则使用当前宿主。
func unpinCompiler(ctx context.Context, root string, o options, out io.Writer) error {
	target := o.values["target"]
	if target == "" {
		project, file, err := compilerBindingPath(root)
		if err != nil {
			return err
		}
		b, err := readCompilerBinding(project, file)
		if err != nil {
			return err
		}
		target = toolchain.HostTarget()
		if b != nil {
			target = b.Compiler.Target
		}
	}
	if !model.SupportedTarget(target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	if err := writeCompilerPin(ctx, root, target, nil); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, map[string]any{"operation": "unpin", "host": model.HostTarget(), "project": root, "target": target})
	}
	if o.values["quiet"] == "" {
		_, err := fmt.Fprintln(out, "已解除工具链版本限制", model.HostTarget(), "->", target)
		return err
	}
	return nil
}
