// Package wasirun 负责校验和执行 WASI 命令行应用。
// 构建时使用的生成器由 wasigen 单独计量并确定性地执行，不继承应用权限。
package wasirun

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"kaede/internal/model"
)

// 模块和描述文件分别限制大小。内存上限以 WebAssembly 页为单位，每页 64 KiB。
const (
	Target         = model.WASITarget
	ThreadsTarget  = model.WASIThreadsTarget
	ABI            = "wasi_snapshot_preview1"
	MaxModuleSize  = 16 << 20
	maxDescriptor  = 1 << 20
	maxMemoryPages = 1024
)

// Capabilities 沿用项目清单的权限分类和名称，供策略文件列出允许的资源。
type Capabilities = model.WASICapabilities

// Permissions 同时保留必需和可选声明，授权阶段只对缺失的必需项报错。
type Permissions = model.WASIPermissions

// ThreadRequirements 记录共享内存的页数范围。只有模块导出了合法的线程入口时，
// Entry 才有值。
type ThreadRequirements struct {
	Entry   string `json:"entry,omitempty"`
	Minimum uint32 `json:"min_pages"`
	Maximum uint32 `json:"max_pages"`
}

// Manifest 将模块的摘要、导入表、目标及线程约束与构建信息放在同一份描述文件中。
// Permissions 只声明应用需要的能力，实际资源由每次运行时的授权决定。
type Manifest struct {
	Threads     *ThreadRequirements `json:"threads,omitempty"`
	Format      int                 `json:"format"`
	Target      string              `json:"target"`
	ABI         string              `json:"abi"`
	Entry       string              `json:"entry"`
	SHA256      string              `json:"sha256"`
	Imports     []string            `json:"imports"`
	Permissions Permissions         `json:"permissions"`
	BuildID     string              `json:"build_id,omitempty"`
	Toolchain   string              `json:"toolchain_sha256,omitempty"`
	Lock        string              `json:"lock_sha256,omitempty"`
	Arguments   []string            `json:"compiler_flags,omitempty"`
}

// readFile 限制单次分配并拒绝非常规文件。返回的切片只暴露实际内容，调用方另行校验摘要。
func readFile(name string, limit int) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: expected a regular file %s", name)
	}
	if info.Size() < 0 || info.Size() > int64(limit) {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: %s exceeds %d bytes", name, limit)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// 多读一个字节以发现 Stat 后增长的文件。长度变短也必须报错，
	// 避免把部分内容当作完整模块或描述文件。
	body := make([]byte, int(info.Size())+1)
	n, err := io.ReadFull(f, body)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	if n != len(body)-1 {
		return nil, fmt.Errorf("INTEGRITY_FAILURE: size changed while reading %s", name)
	}
	return body[:n:n], nil
}

// decode 要求输入恰好包含一个 JSON 值。拒绝未知字段和尾随数据，
// 以免忽略权限或格式配置错误。
func decode(name string, dst any) error {
	body, err := readFile(name, maxDescriptor)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: %s: %w", name, err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("WASI_MODULE_INVALID: trailing JSON in %s", name)
	}
	return nil
}

// digest 生成与应用描述文件中 SHA-256 字段一致的小写十六进制摘要。
func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// readModule 读取模块及同名的 .json 描述文件。仅在描述文件不存在时按裸模块返回，
// 已存在但格式错误、摘要不符或权限无效都会中止加载。
func readModule(file string) ([]byte, *Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		if errors.As(err, new(*os.PathError)) {
			return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
		}
		return nil, nil, err
	}
	sidecar := file + ".json"
	if _, err := os.Lstat(sidecar); errors.Is(err, os.ErrNotExist) {
		return data, nil, nil
	}
	var m Manifest
	if err := decode(sidecar, &m); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if m.Format != 1 || m.ABI != ABI || !model.IsWASI(m.Target) || m.Entry != "_start" {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: unsupported application descriptor %s", sidecar)
	}
	if digest(data) != m.SHA256 {
		return nil, nil, fmt.Errorf("INTEGRITY_FAILURE: %s SHA-256 differs from %s", file, sidecar)
	}
	if err := m.Permissions.Validate(); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	return data, &m, nil
}
