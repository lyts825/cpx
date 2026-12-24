package env

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"kaede/internal/envshim"
	"kaede/internal/platform"
	"github.com/klauspost/compress/zstd"
)

// shimSHA256 保存打包时注入的压缩入口程序摘要，解压前先核对原始字节。
var shimSHA256 string

// shimSource 保护开发构建中可覆盖的入口程序来源，读取时只在锁内取得路径副本。
var shimSource struct {
	sync.RWMutex
	path string
}

// SetShimBinary 设置无内嵌程序时使用的入口二进制路径，优先级高于环境变量。
func SetShimBinary(path string) {
	shimSource.Lock()
	defer shimSource.Unlock()
	shimSource.path = path
}

// installShims 安装统一入口，再为每个工具角色创建对应名称。发行构建先验证并限量解压，
// 开发构建从本地复制。
func installShims(stage, executable, flavor string) error {
	const limit = 32 << 20
	base := envshim.Program(stage, "kaede-shim")
	shimSource.RLock()
	override := shimSource.path
	shimSource.RUnlock()
	if override == "" {
		override = os.Getenv("KAEDE_SHIM_BINARY")
	}
	if len(shimBundle) == 0 {
		if override == "" {
			override = executable
		}
		if override == "" {
			var err error
			override, err = os.Executable()
			if err != nil {
				return err
			}
		}
		if err := copyFile(override, base, 0o755); err != nil {
			return err
		}
	} else {
		if envshim.Digest([]byte(shimBundle)) != shimSHA256 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: 内嵌 shim 摘要不符")
		}
		decoder, err := zstd.NewReader(strings.NewReader(shimBundle), zstd.WithDecoderMaxWindow(1<<20), zstd.WithDecoderMaxMemory(limit))
		if err != nil {
			return err
		}
		defer decoder.Close()
		data, err := io.ReadAll(io.LimitReader(decoder, limit+1))
		if err != nil || len(data) == 0 || len(data) > limit {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: 内嵌 shim 大小无效: %v", err)
		}
		if err := platform.AtomicWrite(base, 0o755, func(out io.Writer) error {
			_, err := io.Copy(out, bytes.NewReader(data))
			return err
		}); err != nil {
			return err
		}
	}
	roles := envshim.Roles
	if flavor == "msvc" {
		// 限制切片容量，确保追加 MSVC 专用角色时不会写到全局角色列表的底层数组。
		roles = append(roles[:len(roles):len(roles)], envshim.MSVCRoles...)
	}
	for _, role := range roles {
		dest := envshim.Program(stage, role)
		var err error
		// Windows 优先用硬链接，其他平台用同目录相对符号链接，文件系统不支持时回退到复制。
		if runtime.GOOS == "windows" {
			err = os.Link(base, dest)
		} else {
			err = os.Symlink(filepath.Base(base), dest)
		}
		if err != nil {
			if err := copyFile(base, dest, 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}
