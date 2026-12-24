package model

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// ToolchainFile 是工程根目录内可选的工具链约束文件，与依赖锁分开维护。
const ToolchainFile = "kaede-toolchain.toml"

// maxPinBytes 限制工程工具链约束文件的最大长度，避免为少量宿主与目标记录读取异常大的输入。
const maxPinBytes = 64 << 10

// ToolchainPin 只约束独立选出的工具链身份。
// 工程不能借此指定下载地址、主机程序路径或命令行。
type ToolchainPin struct {
	Host    string `toml:"host" json:"host"`
	Target  string `toml:"target" json:"target"`
	Flavor  string `toml:"flavor" json:"flavor"`
	Version string `toml:"version" json:"version"`
	SHA256  string `toml:"sha256" json:"sha256"`
}

// ToolchainPins 按主机与目标组合保存约束，同一工程可分别固定多种交叉编译工具链。
type ToolchainPins struct {
	Format  int            `toml:"format"`
	Entries []ToolchainPin `toml:"toolchain"`
}

// ForTarget 只查找当前主机到指定目标的约束。返回条目的副本，未约束的组合返回 nil。
func (pins ToolchainPins) ForTarget(target string) *ToolchainPin {
	for _, p := range pins.Entries {
		if p.Host == HostTarget() && p.Target == target {
			return &p
		}
	}
	return nil
}

// validate 检查平台组合唯一且受支持，并要求工具链版本和小写摘要能稳定比较。
func (pins ToolchainPins) validate() error {
	if pins.Format != 1 {
		return fmt.Errorf("unsupported format %d", pins.Format)
	}
	seen := make(map[[2]string]bool)
	for _, p := range pins.Entries {
		key := [2]string{p.Host, p.Target}
		if seen[key] || (p.Host != WindowsTarget && p.Host != LinuxTarget) || !SupportedTarget(p.Target) ||
			(p.Target == MSVCTarget && p.Host != WindowsTarget) {
			return fmt.Errorf("invalid or duplicate toolchain pair %q -> %q", p.Host, p.Target)
		}
		seen[key] = true
		if !ValidName(p.Flavor) || !validDigest(p.SHA256) || p.SHA256 != strings.ToLower(p.SHA256) ||
			p.Version == "" || len(p.Version) > 512 || strings.TrimSpace(p.Version) != p.Version ||
			strings.IndexFunc(p.Version, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid flavor, version or sha256 for %s -> %s", p.Host, p.Target)
		}
	}
	return nil
}

// Encode 写出前复用读取时的校验规则和大小限制，防止生成无法重新加载的约束文件。
func (pins ToolchainPins) Encode() ([]byte, error) {
	if err := pins.validate(); err != nil {
		return nil, err
	}
	data, err := toml.Marshal(pins)
	if len(data) > maxPinBytes {
		return nil, fmt.Errorf("%s exceeds 64 KiB", ToolchainFile)
	}
	return data, err
}

// ReadToolchainPins 文件缺失时返回空的格式 1 配置。已存在的文件必须是有界的普通文件，
// 未知字段、缺少格式号或内容不合法都会作为配置错误返回。
func ReadToolchainPins(root string) (pins ToolchainPins, err error) {
	pins.Format = 1
	if root == "" {
		return pins, nil
	}
	path := filepath.Join(root, ToolchainFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return pins, nil
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("CONFIG_INVALID: %s: %w", path, err)
		}
	}()
	if err != nil {
		return pins, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPinBytes {
		return pins, errors.New("expected a regular file no larger than 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return pins, err
	}
	defer f.Close()
	// 路径检查和打开之间文件可能被替换。核对句柄身份后仍限制读取量，防止文件继续增长。
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return pins, errors.New("toolchain file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPinBytes+1))
	if err != nil {
		return pins, err
	}
	if len(data) > maxPinBytes {
		return pins, errors.New("toolchain file exceeds 64 KiB")
	}
	// 清除为文件缺失情况设置的默认值，要求实际文件显式声明格式。
	pins.Format = 0
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&pins); err != nil {
		return pins, err
	}
	return pins, pins.validate()
}
