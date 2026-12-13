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

	"cpx/internal/envshim"
	"cpx/internal/platform"
	"github.com/klauspost/compress/zstd"
)

var shimSHA256 string
var shimSource struct {
	sync.RWMutex
	path string
}

func SetShimBinary(path string) {
	shimSource.Lock()
	defer shimSource.Unlock()
	shimSource.path = path
}

func installShims(stage, executable, flavor string) error {
	const limit = 32 << 20
	base := envshim.Program(stage, "cpx-shim")
	shimSource.RLock()
	override := shimSource.path
	shimSource.RUnlock()
	if override == "" {
		override = os.Getenv("CPX_SHIM_BINARY")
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
		roles = append(roles[:len(roles):len(roles)], envshim.MSVCRoles...)
	}
	for _, role := range roles {
		dest := envshim.Program(stage, role)
		var err error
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
