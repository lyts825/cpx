// Package bininspect 静态读取原生可执行文件和共享库的装载信息，供打包和 SDK 校验使用，
// 全程不装载或运行被检查文件。
package bininspect

import (
	"fmt"
	"strconv"
	"strings"

	"kaede/internal/platform"
)

// Image 保存导入库名、搜索路径、装载标识和 glibc 版本需求。
// Signature 只表示 PE 安全目录声明了签名数据，不能据此判断签名有效。
type Image struct {
	Imports, Search []string
	Identity, GLIBC string
	Signature       bool
}

// Inspect 按目标平台选择 PE 或 ELF 解析器，
// 要求实际映像类型与调用方声明的可执行文件或共享库相符。
func Inspect(target, filename string, executable bool) (Image, error) {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return inspectPE(filename, executable)
	case platform.LinuxTarget:
		return inspectELF(filename, executable)
	default:
		return Image{}, fmt.Errorf("unsupported binary target %q", target)
	}
}

// SystemImport 判断依赖能否交给目标系统提供，其他库需要从随包分发的运行时文件中解析。
func SystemImport(target, name string) bool {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return platform.WindowsSystemDLL(name)
	case platform.LinuxTarget:
		switch name {
		case "ld-linux-x86-64.so.2", "libanl.so.1", "libBrokenLocale.so.1", "libc.so.6", "libdl.so.2", "libm.so.6",
			"libpthread.so.0", "libresolv.so.2", "librt.so.1", "libutil.so.1":
			return true
		}
	}
	return false
}

// ValidateBaseline 比较 Linux 映像所需的最高 glibc 版本与编译目标指定的部署基线，
// 缺少版本约束时跳过比较。
func ValidateBaseline(target, compilerTarget, filename string, image Image) error {
	if target != platform.LinuxTarget || image.GLIBC == "" {
		return nil
	}
	_, baseline, ok := strings.Cut(compilerTarget, "-gnu.")
	if !ok {
		return nil
	}
	limit, err := parseVersion(baseline)
	if err != nil {
		return fmt.Errorf("invalid deployment baseline in compiler target %q: %w", compilerTarget, err)
	}
	actual, err := parseVersion(image.GLIBC)
	if err != nil {
		return err
	}
	if actual.newerThan(limit) {
		return fmt.Errorf("%s requires glibc %s above the deployment baseline %s", filename, image.GLIBC, baseline)
	}
	return nil
}

// version 将版本号各段分开存储，避免按字符串顺序比较多位数字时误判。
type version [3]uint64

// parseVersion 解析两段或三段的十进制版本号，省略的补丁号按零参与比较。
func parseVersion(value string) (version, error) {
	var result version
	parts := strings.Split(value, ".")
	if len(parts) < 2 || len(parts) > len(result) {
		return result, fmt.Errorf("invalid version %q", value)
	}
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return result, fmt.Errorf("invalid version %q", value)
		}
		result[i] = number
	}
	return result, nil
}

// newerThan 从主版本开始逐段比较，由首个不同的数值决定新旧，相同版本返回假。
func (v version) newerThan(other version) bool {
	for i, value := range v {
		if value != other[i] {
			return value > other[i]
		}
	}
	return false
}
