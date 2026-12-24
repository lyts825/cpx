package toolchain

import (
	"fmt"

	"kaede/internal/model"
)

// Pin 提取可写入项目工具链固定记录的身份，保留宿主、目标、种类、版本和内容摘要，
// 排除本机安装路径。
func (t *Tools) Pin() model.ToolchainPin {
	return model.ToolchainPin{Host: HostTarget(), Target: t.Target, Flavor: t.Flavor, Version: t.Version, SHA256: t.ID}
}

// RequirePin 下载前可用发布信息预检，打开后再核对实际工具的完整身份。
// Visual Studio 的身份依赖本机快照，必须等快照生成后才能核对。
func RequirePin(root, cache, target string, t *Tools) error {
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return err
	}
	want := pins.ForTarget(target)
	if want == nil {
		return nil
	}
	var got model.ToolchainPin
	if t != nil {
		got = t.Pin()
	} else {
		if target == model.MSVCTarget {
			return nil
		}
		d, err := Describe(cache, target)
		if err != nil {
			return err
		}
		got = model.ToolchainPin{Host: HostTarget(), Target: target, Flavor: d.Flavor, Version: d.Version, SHA256: d.Digest}
	}
	if got != *want {
		return fmt.Errorf("TOOLCHAIN_MISMATCH: %s 要求 %s -> %s 使用 %s %s (%s)，当前选择 %s %s (%s)。请切换到匹配的发行版或本机绑定，确认升级后再运行 kaede compiler pin --target %s",
			model.ToolchainFile, want.Host, want.Target, want.Flavor, want.Version, want.SHA256, got.Flavor, got.Version, got.SHA256, target)
	}
	return nil
}
