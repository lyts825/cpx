package actioncache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"cpx/internal/platform"
)

// Session 在整次构建中持有缓存共享锁，让并发动作可以验证、延迟读取和发布产物。
// 构建方应在视图发布后关闭会话，防止清理程序提前回收仍在引用的内容。
type Session struct {
	store
	mu      sync.RWMutex
	release func() error
	paths   sync.Map // normalized destination path -> *sync.Mutex
}

// OpenSession 将缓存目录固定为绝对路径并取得共享锁，成功后由调用方负责关闭会话。
func OpenSession(ctx context.Context, cacheDir string) (*Session, error) {
	if cacheDir == "" {
		return nil, errors.New("action cache directory is required")
	}
	dir, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	s := store{dir}
	release, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return nil, err
	}
	return &Session{store: s, release: release}, nil
}

// Close 等待正在执行的会话操作退出再释放缓存锁。清空释放函数后可安全重复关闭。
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release == nil {
		return nil
	}
	err := s.release()
	s.release = nil
	return err
}

// Run 允许同一会话并发执行多个动作。整个动作期间持有读锁，
// 确保关闭操作不会提前释放缓存保护，也禁止把其他缓存目录的内容混入会话。
func (s *Session) Run(ctx context.Context, a Action) (Result, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return Result{}, errors.New("action cache session is closed")
	}
	if a.CacheDir != "" {
		dir, err := filepath.Abs(a.CacheDir)
		if err != nil {
			return Result{}, err
		}
		if pathID(dir) != pathID(s.dir) {
			return Result{}, fmt.Errorf("action cache %s does not match the active session %s", dir, s.dir)
		}
	}
	a.CacheDir, a.session = s.dir, s
	return runAction(ctx, a)
}

// Artifact 引用当前会话已验证的内容对象。下游可直接使用其摘要计算输入键，
// 只有需要调用实际工具时才必须写出文件。
type Artifact struct {
	session *Session
	entry   manifestEntry
}

// Name 返回声明输出的文件名，不包含临时目录。
func (a *Artifact) Name() string { return a.entry.Name }

// Digest 返回带算法前缀的内容摘要，下游可据此引用尚未写出的产物。
func (a *Artifact) Digest() string { return a.entry.Digest }

// Mode 返回安装时应恢复的权限，内容存储中共享对象的权限可能与之不同。
func (a *Artifact) Mode() os.FileMode { return os.FileMode(a.entry.Mode) }

// ReadBounded 在调用方给定的格式大小限制内读取并复核小型产物，无需先在工作区创建副本。
func (a *Artifact) ReadBounded(ctx context.Context, limit int64) ([]byte, error) {
	if a == nil || a.session == nil || limit <= 0 {
		return nil, errors.New("invalid action artifact read")
	}
	s := a.session
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return nil, errors.New("action cache session is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := s.objectPath(a.Digest())
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid action artifact or size exceeds %d", limit)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// 实际读取时多允许一个字节，以识别文件在检查大小之后增长的情况。
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit || bytesDigest(data) != a.Digest() {
		return nil, fmt.Errorf("INTEGRITY_FAILURE: changed action artifact %s", a.Name())
	}
	return data, nil
}

// Materialize 复制已验证的内容到独立文件。复制期间再次计算摘要，
// 防止校验后发生的缓存变化进入目标文件。
func (a *Artifact) Materialize(ctx context.Context, dst string) error {
	if a == nil || a.session == nil {
		return errors.New("unverified action artifact")
	}
	s := a.session
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return errors.New("action cache session is closed")
	}
	absolute, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	return a.materialize(ctx, absolute)
}

// materialize 在会话读锁内按目标路径串行化复制。等待同一文件时可能已取消，
// 取得路径锁后需要再次检查上下文。
func (a *Artifact) materialize(ctx context.Context, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := a.session
	if under(filepath.Join(s.dir, "action-cas"), dst) {
		return fmt.Errorf("cannot materialize an action artifact inside the content store: %s", dst)
	}
	lock, _ := s.paths.LoadOrStore(pathID(dst), &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	source := s.objectPath(a.Digest())
	object, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("materialize action artifact %s: %w", dst, err)
	}
	if !object.Mode().IsRegular() {
		return fmt.Errorf("cannot materialize non-file action artifact %s", source)
	}
	// 只有目的文件独立于缓存对象、权限一致且内容相同才能省略复制。
	// 硬链接会让消费方的后续写入改变缓存，因此必须替换。
	if info, err := os.Lstat(dst); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == a.Mode() && !os.SameFile(info, object) {
		if digest, err := fileDigest(dst); err == nil && digest == a.Digest() {
			return nil
		}
	}
	if err := copyFile(source, dst, a.Mode(), a.Digest()); err != nil {
		return fmt.Errorf("materialize action artifact %s: %w", dst, err)
	}
	return nil
}

// inputDigest 延迟输入在写出前使用会话内的已验证摘要。写出后再按实际文件计算，
// 才能发现本地修改。
func (a Action) inputDigest(input Input) (string, error) {
	if input.Artifact != nil && !a.materialized {
		return input.Artifact.Digest(), nil
	}
	return fileDigest(input.Path)
}

// prepareExecution 只在扫描或执行需要文件时准备暂存区并写出上游产物。
// 同一次尝试中重复调用不会重复复制。
func (a *Action) prepareExecution(ctx context.Context, staged *actionStage) error {
	if err := staged.ensure(); err != nil {
		return err
	}
	if a.materialized {
		return nil
	}
	for _, input := range a.Inputs {
		if input.Artifact != nil {
			if err := input.Artifact.materialize(ctx, input.Path); err != nil {
				return err
			}
		}
	}
	a.materialized = true
	return nil
}

// attachArtifacts 按输出清单的原顺序生成会话内引用，
// 独立调用不允许产物引用越过锁的生命周期。
func (a Action) attachArtifacts(result *Result, manifest outputManifest) {
	if a.session == nil {
		return
	}
	result.Artifacts = make([]*Artifact, len(manifest.Outputs))
	for i, entry := range manifest.Outputs {
		result.Artifacts[i] = &Artifact{session: a.session, entry: entry}
	}
}
