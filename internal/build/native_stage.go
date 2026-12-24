package build

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"kaede/internal/platform"
)

// nativeStage 管理一次原生构建的临时目录与工具沙箱。缓存全部命中时可以省去目录创建。
type nativeStage struct {
	path    string
	once    sync.Once
	created bool
	err     error
	sandbox nativeToolSandbox
}

// newNativeStage 在工作目录下分配随机名称，仅记录路径，首次需要写入时再创建。
func newNativeStage(work string) *nativeStage {
	var id [8]byte
	rand.Read(id[:])
	return &nativeStage{path: filepath.Join(work, "n-"+hex.EncodeToString(id[:]))}
}

// prepare 让所有并发任务共用一次创建结果。创建失败会被记住，避免部分任务误用同名目录。
func (s *nativeStage) prepare() error {
	s.once.Do(func() {
		s.err = makeBuildDirectory(filepath.Dir(s.path))
		if s.err == nil {
			s.err = os.Mkdir(s.path, 0o755)
			s.created = s.err == nil
		}
	})
	return s.err
}

// close 只删除本次成功创建的目录。无论目录清理是否成功，都尝试关闭沙箱并合并错误。
func (s *nativeStage) close() error {
	if !s.created {
		return s.sandbox.close()
	}
	if err := platform.RemoveAll(s.path); err != nil {
		return errors.Join(fmt.Errorf("clean native staging directory %s: %w", s.path, err), s.sandbox.close())
	}
	s.created = false
	return s.sandbox.close()
}
