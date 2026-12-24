package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/model"
	"kaede/internal/toolchain"
)

// compilerInfo 不运行编译器或安装工具链，
// 仅根据本机绑定、文件状态和缓存描述报告所选目标的配置与版本约束。
func compilerInfo(root string, b *compilerBinding, o options, out io.Writer) error {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	target := o.values["target"]
	if target != "" && !model.SupportedTarget(target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	var d toolchain.Description
	// 工程存在绑定并不代表本次目标会使用它。显式选择其他目标时展示相应的默认工具链。
	active := b != nil && (target == "" || target == b.Compiler.Target)
	if active {
		c := b.Compiler
		d = toolchain.Description{Target: c.Target, Flavor: c.Family, Version: b.Version, Digest: b.Digest, Status: "bound", Root: filepath.Dir(c.CC), CC: c.CC, CXX: c.CXX, AR: c.AR, Linker: c.Linker}
		switch c.Family {
		case "clang-msvc":
			d.Flavor = "msvc"
		case "msvc":
			d.Flavor = "msvc-cl"
		}
		for _, file := range []string{c.CC, c.CXX, c.AR, c.Linker} {
			if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
				d.Status = "missing"
				break
			}
		}
	} else {
		d, err = toolchain.Describe(cache, cmp.Or(target, toolchain.HostTarget()))
		if err != nil {
			return err
		}
	}
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return err
	}
	pin := pins.ForTarget(d.Target)
	// 只有版本和摘要都可用时才比较约束，缺少证据时保持“待校验”，避免将未知状态显示为不匹配。
	var matches *bool
	if pin != nil && d.Digest != "" && d.Version != "" {
		ok := pin.SHA256 == d.Digest && pin.Version == d.Version && pin.Flavor == d.Flavor
		matches = &ok
	}
	if o.values["json"] != "" {
		return writeJSON(out, struct {
			toolchain.Description
			Project string              `json:"project"`
			Bound   bool                `json:"bound"`
			Binding *compilerBinding    `json:"binding"`
			Active  bool                `json:"binding_active"`
			Pin     *model.ToolchainPin `json:"pin,omitempty"`
			Matches *bool               `json:"pin_matches,omitempty"`
		}{d, root, b != nil, b, active, pin, matches})
	}
	if active {
		fmt.Fprintln(out, "当前工程绑定", b.Compiler.ID)
	} else {
		fmt.Fprintln(out, "当前工程使用默认工具链")
	}
	labels := map[string]string{"installed": "已安装", "not_installed": "尚未安装", "damaged": "安装不完整", "unavailable": "当前发行文件未提供", "requires_host": "需要本机 Visual Studio 与 Windows SDK", "bound": "已绑定", "missing": "绑定路径缺失"}
	fmt.Fprintf(out, "目标平台 %s\n状态 %s\n", d.Target, labels[d.Status])
	if d.Archive != "" && !d.Embedded {
		fmt.Fprintln(out, "独立工具链包", d.Archive)
	}
	if pin != nil {
		status := "待校验"
		if matches != nil {
			status = "不匹配"
			if *matches {
				status = "匹配"
			}
		}
		fmt.Fprintf(out, "工程要求 %s %s %s（%s）\n", pin.Flavor, pin.Version, pin.SHA256, status)
	}
	for _, item := range [][2]string{{"工具链", d.Flavor}, {"版本", d.Version}, {"C 编译器", d.CC}, {"C++ 编译器", d.CXX}, {"归档器", d.AR}, {"链接器", d.Linker}, {"工具链摘要", d.Digest}} {
		if item[1] != "" {
			if _, err := fmt.Fprintln(out, item[0], item[1]); err != nil {
				return err
			}
		}
	}
	return nil
}
