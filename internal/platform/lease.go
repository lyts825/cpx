package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LeaseMode 指定资源可由多个使用者共享，还是必须由当前操作独占。零值为共享模式。
type LeaseMode bool

// 普通缓存使用者之间可共享租约，清理等需要排他的操作使用独占租约。
// 等待锁时按固定间隔重新尝试并检查取消信号。
const (
	SharedLease    LeaseMode = false
	ExclusiveLease LeaseMode = true
	leaseInterval            = 40 * time.Millisecond
	cacheLeaseName           = "cache-operation.lock"
)

// cacheLeaseKey 为上下文中的缓存租约提供包内专用键，避免与其他上下文值冲突。
type cacheLeaseKey struct{}

// cacheLease 跟踪一条命令及其子操作共用的文件锁。closed 阻止新的借用，
// users 归零后才真正解锁。
type cacheLease struct {
	path    string
	mode    LeaseMode
	release func() error
	mu      sync.Mutex
	users   int
	closed  bool
}

// LeaseCache 在命令使用缓存期间持有共享租约。为保持加锁顺序，先取得此租约，
// 再申请单个缓存对象的租约。
func LeaseCache(ctx context.Context, cacheDir string) (func() error, error) {
	_, release, err := LeaseCacheContext(ctx, cacheDir, SharedLease)
	return release, err
}

// LeaseCacheContext 返回携带缓存租约的上下文，嵌套操作可借用同一把锁。
// 外层释放后不再接受新借用，最后一个已有使用者退出时才释放底层锁。
func LeaseCacheContext(ctx context.Context, cacheDir string, mode LeaseMode) (context.Context, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, err
	}
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, mode)
		return ctx, release, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		release, acquired, err := tryCacheOperation(path, mode)
		if err != nil {
			return nil, nil, err
		}
		if acquired {
			ctx, release := withCacheLease(ctx, path, mode, release)
			return ctx, release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryCollectCache 仅在没有其他使用者时取得独占租约。
// 整个回收过程及各项子清理都必须在该租约内完成。
func TryCollectCache(cacheDir string) (release func() error, acquired bool, err error) {
	_, release, acquired, err = TryCollectCacheContext(context.Background(), cacheDir)
	return release, acquired, err
}

// TryCollectCacheContext 只尝试一次独占缓存，并向子清理返回可复用的上下文。
// 正常竞争时 acquired 为 false，错误为空。
func TryCollectCacheContext(ctx context.Context, cacheDir string) (context.Context, func() error, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, false, err
	}
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, ExclusiveLease)
		return ctx, release, err == nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, false, err
	}
	release, acquired, err := tryCacheOperation(path, ExclusiveLease)
	if !acquired || err != nil {
		return nil, nil, false, err
	}
	ctx, release = withCacheLease(ctx, path, ExclusiveLease, release)
	return ctx, release, true, nil
}

// withCacheLease 把首次获取计为一个使用者，返回的释放函数只生效一次，
// 并在减少计数前关闭新的借用入口。
func withCacheLease(ctx context.Context, path string, mode LeaseMode, release func() error) (context.Context, func() error) {
	lease := &cacheLease{path: path, mode: mode, release: release, users: 1}
	return context.WithValue(ctx, cacheLeaseKey{}, lease), sync.OnceValue(func() error {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		lease.closed = true
		return lease.releaseUser()
	})
}

// borrow 只复用相同路径且权限足够的活动租约。拒绝在嵌套调用中将共享锁升级为独占锁，
// 避免等待自身释放。
func (l *cacheLease) borrow(path string, mode LeaseMode) (func() error, error) {
	if path != l.path {
		return nil, fmt.Errorf("cache %s is outside the lease for %s", filepath.Dir(path), filepath.Dir(l.path))
	}
	if mode == ExclusiveLease && l.mode != ExclusiveLease {
		return nil, fmt.Errorf("exclusive cache lease required for %s", filepath.Dir(path))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, fmt.Errorf("cache lease has been released for %s", filepath.Dir(path))
	}
	l.users++
	return sync.OnceValue(func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.releaseUser()
	}), nil
}

// releaseUser 由持有 mu 的调用方执行。只有最后一个使用者负责释放底层锁并接收释放错误。
func (l *cacheLease) releaseUser() error {
	l.users--
	if l.users == 0 {
		return l.release()
	}
	return nil
}

// tryCacheOperation 先取得目录租约，再尝试锁定缓存操作文件。
// 两步中的任一步失败都要回收已取得的资源。
func tryCacheOperation(lockPath string, mode LeaseMode) (func() error, bool, error) {
	// 清空缓存时可能替换旧锁文件。短期目录租约防止新命令在切换期间锁到另一个文件，
	// 成功后只需长期保留文件租约。
	admit, acquired, err := tryDirectoryLease(filepath.Dir(lockPath), true)
	if err != nil || !acquired {
		return nil, false, err
	}
	release, acquired, err := TryLeaseFile(lockPath, mode)
	if err := errors.Join(err, admit()); err != nil {
		if release != nil {
			err = errors.Join(err, release())
		}
		return nil, false, err
	}
	return release, acquired, nil
}

// cacheLeasePath 用缓存目录的绝对路径定位固定锁文件。拒绝空路径，
// 以免隐式使用当前工作目录。
func cacheLeasePath(cacheDir string) (string, error) {
	if cacheDir == "" {
		return "", errors.New("cache directory is empty")
	}
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, cacheLeaseName), nil
}

// LeaseFile 等待文件租约或上下文取消。父目录必须存在，
// 其他进程可能使用锁文件期间应保持其路径不变。
func LeaseFile(ctx context.Context, path string, mode LeaseMode) (func() error, error) {
	return LeaseFileWithFlags(ctx, path, mode, os.O_RDONLY|os.O_CREATE)
}

// LeaseFileWithFlags 由调用方按 os.OpenFile 的约定选择创建和访问标志。只在竞争时等待，
// 打开或加锁失败直接返回。
func LeaseFileWithFlags(ctx context.Context, path string, mode LeaseMode, flags int) (func() error, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, acquired, err := tryFileLease(path, mode, flags)
		if err != nil || acquired {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryLeaseFile 在与 LeaseFile 相同的固定文件上尝试一次加锁，
// 用 acquired 区分正常竞争和实际错误。
func TryLeaseFile(path string, mode LeaseMode) (release func() error, acquired bool, err error) {
	return tryFileLease(path, mode, os.O_RDONLY|os.O_CREATE)
}

// tryFileLease 加锁前拒绝已存在的非常规文件。成功后包装释放函数，
// 避免重复解锁或关闭同一个句柄。
func tryFileLease(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("expected a regular lock file at %s", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	release, acquired, err := tryLockFile(path, mode, flags)
	if acquired {
		release = sync.OnceValue(release)
	}
	return release, acquired, err
}
