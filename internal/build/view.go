package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// 当前视图指针与各代实际目录分开保存。新目录只使用摘要前缀以缩短路径，复用时仍需核对内容。
const (
	currentView      = ".current"
	viewDigestPrefix = 20
)

// workspaceLease 在工作区状态目录中取得共享或独占锁。调用方先锁工作区，
// 再锁具体配置或视图。
func workspaceLease(ctx context.Context, root string, mode platform.LeaseMode) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state := filepath.Join(root, ".kaede")
	dir := filepath.Join(state, "leases")
	if err := makeBuildDirectory(state); err != nil {
		return nil, err
	}
	if err := makeBuildDirectory(dir); err != nil {
		return nil, err
	}
	return platform.LeaseFile(ctx, filepath.Join(dir, "workspace.lock"), mode)
}

// makeBuildDirectory 只创建路径的最后一级。目录已存在时仍要检查路径类型，
// 避免继续使用不合格的目录。
func makeBuildDirectory(path string) error {
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	_, err := platform.DirectoryExists(path)
	return err
}

// validViewGeneration 接受短摘要和早期使用的完整摘要。
// 可选的数字后缀标识同名目录不可复用时创建的替代视图。
func validViewGeneration(name string) bool {
	base, suffix, hasSuffix := strings.Cut(name, "-")
	return (len(base) == viewDigestPrefix || len(base) == 64) && strings.Trim(base, "0123456789abcdef") == "" &&
		(!hasSuffix || suffix != "" && strings.Trim(suffix, "0123456789") == "")
}

// reuseCurrentView 在共享发布锁内确认当前代与待发布清单一致。返回空路径且无错误时，
// 调用方应重新准备产物。
func reuseCurrentView(ctx context.Context, state, target, profile, digest string, files []productFile) (view string, release func() error, resultErr error) {
	views := filepath.Join(state, "view")
	targetViews := filepath.Join(views, target)
	mode := filepath.Join(targetViews, profile)
	leases := filepath.Join(mode, ".leases")
	for _, dir := range []string{views, targetViews, mode, leases} {
		if exists, err := platform.DirectoryExists(dir); err != nil || !exists {
			return "", nil, err
		}
	}
	unlock, err := platform.LeaseFile(ctx, filepath.Join(mode, ".publish.lock"), platform.SharedLease)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err := unlock(); err != nil {
			resultErr = errors.Join(resultErr, err)
			if release != nil {
				resultErr = errors.Join(resultErr, release())
				release = nil
			}
		}
	}()
	generation, err := readCurrentView(mode)
	name, _, nested := strings.Cut(generation, "-")
	if err != nil || name == "" || !strings.HasPrefix(digest, name) {
		return "", nil, nil
	}
	view = filepath.Join(mode, generation)
	if exists, err := platform.DirectoryExists(view); err != nil || !exists {
		return "", nil, nil
	}
	// 带后缀的视图将产品树放在唯一的 products 子目录中，检查时不能忽略同级多出的文件。
	if nested {
		entries, err := os.ReadDir(view)
		if err != nil || len(entries) != 1 || entries[0].Name() != "products" || !entries[0].IsDir() {
			return "", nil, nil
		}
		view = filepath.Join(view, "products")
	}
	if err := verifyProductTree(ctx, view, files); err != nil {
		return "", nil, ctx.Err()
	}
	// 释放发布锁前先取得该代的读锁，避免两把锁交接时清理任务删除已验证的目录。
	release, err = platform.LeaseFile(ctx, filepath.Join(leases, generation+".lock"), platform.SharedLease)
	return view, release, err
}

// publish 在工作区锁内校验产物，再独占发布锁来创建或复用视图。
// 取得新一代的读锁以后才能更新当前代指针，调用方用返回的释放函数结束读取。
func publish(ctx context.Context, stage, state, target, profile, digest string, files []productFile, finishStage func() error, deferView func(func() error)) (view string, release func() error, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if err := verifyProductTree(ctx, stage, files); err != nil {
		return "", nil, err
	}
	views := filepath.Join(state, "view")
	targetViews := filepath.Join(views, target)
	mode := filepath.Join(targetViews, profile)
	leases := filepath.Join(mode, ".leases")
	for _, dir := range []string{views, targetViews, mode, leases} {
		if err := makeBuildDirectory(dir); err != nil {
			return "", nil, err
		}
	}
	unlock, err := platform.LeaseFile(ctx, filepath.Join(mode, ".publish.lock"), platform.ExclusiveLease)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err := unlock(); err != nil {
			resultErr = errors.Join(resultErr, err)
			if release != nil {
				resultErr = errors.Join(resultErr, release())
				release = nil
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	view, generation, err := materializeView(ctx, stage, mode, digest, files)
	if err != nil {
		return "", nil, err
	}
	if err := finishStage(); err != nil {
		return "", nil, err
	}
	release, err = platform.LeaseFile(ctx, filepath.Join(leases, generation+".lock"), platform.SharedLease)
	if err != nil {
		return "", nil, err
	}
	// 延迟激活时本次发布锁已在函数返回时释放，回调执行时需要重新独占该锁。
	if deferView != nil {
		deferView(func() (err error) {
			unlock, err := platform.LeaseFile(ctx, filepath.Join(mode, ".publish.lock"), platform.ExclusiveLease)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, unlock()) }()
			return activateView(ctx, mode, generation)
		})
	} else if err := activateView(ctx, mode, generation); err != nil {
		return "", nil, errors.Join(err, release())
	}
	return view, release, nil
}

// activateView 切换当前代并尝试回收旧目录。调用方必须同时持有发布锁和新一代的读锁。
func activateView(ctx context.Context, mode, generation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if current, _ := readCurrentView(mode); current != generation {
		if err := platform.WriteFile(filepath.Join(mode, currentView), []byte(generation+"\n"), 0o644); err != nil {
			return err
		}
	}
	// 切换已成功。仍有读者或暂时无法访问的旧目录，留给后续回收任务重试。
	_, _ = sweepViewMode(ctx, mode, generation, false)
	return nil
}

// materializeView 优先以摘要前缀为目录名，只有逐项验证通过才复用已有目录，
// 同时返回实际路径和代名。
func materializeView(ctx context.Context, stage, mode, digest string, files []productFile) (view, generation string, err error) {
	name := digest[:viewDigestPrefix]
	view = filepath.Join(mode, name)
	if _, err := os.Lstat(view); errors.Is(err, os.ErrNotExist) {
		return view, name, platform.PublishNewDirectory(stage, view)
	} else if err != nil {
		return "", "", err
	}
	if exists, err := platform.DirectoryExists(view); err == nil && exists {
		if err := verifyProductTree(ctx, view, files); err == nil {
			return view, name, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	// 已有目录可能损坏或遭到外部修改。保留旧读者正在使用的路径，将替代产物放在旁边。
	dir, err := os.MkdirTemp(mode, name+"-")
	if err != nil {
		return "", "", err
	}
	view = filepath.Join(dir, "products")
	if err := platform.PublishNewDirectory(stage, view); err != nil {
		_ = platform.RemoveAll(dir)
		return "", "", err
	}
	return view, filepath.Base(dir), nil
}

// PruneViews 回收工作区中无人使用的历史视图。dry 仅计数。尚无当前代指针的旧配置，
// 等首次成功构建后再清理，避免误删仍在使用的产物。
func PruneViews(ctx context.Context, root string, dry bool) (removed int, resultErr error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return 0, err
	}
	state := filepath.Join(root, ".kaede")
	views := filepath.Join(state, "view")
	for _, dir := range []string{state, views} {
		if ok, err := platform.DirectoryExists(dir); err != nil || !ok {
			return 0, err
		}
	}
	release, err := workspaceLease(ctx, root, platform.SharedLease)
	if err != nil {
		return 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	targets, err := os.ReadDir(views)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, target := range targets {
		if !target.IsDir() || !model.SupportedTarget(target.Name()) {
			continue
		}
		dir := filepath.Join(views, target.Name())
		profiles, err := os.ReadDir(dir)
		if err != nil {
			resultErr = errors.Join(resultErr, err)
			continue
		}
		for _, profile := range profiles {
			if !profile.IsDir() || !packageRelative(profile.Name()) {
				continue
			}
			n, err := sweepPublishedViews(ctx, filepath.Join(dir, profile.Name()), dry)
			removed += n
			if err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}
	return removed, resultErr
}

// sweepPublishedViews 独占发布锁后重新读取当前代。只有当前视图确实存在时，
// 才能据此识别历史目录。
func sweepPublishedViews(ctx context.Context, mode string, dry bool) (removed int, resultErr error) {
	if _, err := os.Lstat(filepath.Join(mode, currentView)); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(mode, ".publish.lock"), platform.ExclusiveLease)
	if err != nil {
		return 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	generation, err := readCurrentView(mode)
	if err != nil {
		return 0, err
	}
	if generation == "" {
		return 0, nil
	}
	view := filepath.Join(mode, generation)
	if exists, err := platform.DirectoryExists(view); err != nil || !exists {
		return 0, errors.Join(fmt.Errorf("current build view is unavailable in %s", mode), err)
	}
	if strings.Contains(generation, "-") {
		if exists, err := platform.DirectoryExists(filepath.Join(view, "products")); err != nil || !exists {
			return 0, errors.Join(fmt.Errorf("current build view is unavailable in %s", mode), err)
		}
	}
	return sweepViewMode(ctx, mode, generation, dry)
}

// readCurrentView 读取单行的当前代指针。文件不存在表示尚未发布，
// 类型、大小或格式异常则报错。
func readCurrentView(mode string) (string, error) {
	file := filepath.Join(mode, currentView)
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 80 {
		return "", fmt.Errorf("invalid current build view in %s", mode)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	generation, ok := strings.CutSuffix(string(data), "\n")
	if !ok || !validViewGeneration(generation) {
		return "", fmt.Errorf("invalid current build view in %s", mode)
	}
	return generation, nil
}

// sweepViewMode 仅处理符合命名规则的非当前代目录。逐个尝试取得独占锁，
// 跳过仍有读者的目录并汇总错误。
func sweepViewMode(ctx context.Context, mode, generation string, dry bool) (removed int, resultErr error) {
	leases := filepath.Join(mode, ".leases")
	if err := makeBuildDirectory(leases); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(mode)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(resultErr, err)
		}
		name := entry.Name()
		if name == generation || !entry.IsDir() || !validViewGeneration(name) {
			continue
		}
		view := filepath.Join(mode, name)
		if exists, err := platform.DirectoryExists(view); err != nil || !exists {
			resultErr = errors.Join(resultErr, err)
			continue
		}
		file := filepath.Join(leases, name+".lock")
		// 预演时若尚无锁文件，直接计数，避免为即将回收的目录创建锁文件。
		if dry {
			if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
				removed++
				continue
			} else if err != nil {
				resultErr = errors.Join(resultErr, err)
				continue
			}
		}
		release, acquired, err := platform.TryLeaseFile(file, platform.ExclusiveLease)
		if err != nil || !acquired {
			resultErr = errors.Join(resultErr, err)
			continue
		}
		if dry {
			removed++
			resultErr = errors.Join(resultErr, release())
			continue
		}
		err = platform.RemoveAll(view)
		unlockErr := release()
		if err == nil {
			removed++
			if unlockErr == nil {
				// 外层仍持有配置的发布锁，删除这份锁文件时不会有新读者进入已移除的视图。
				unlockErr = platform.Remove(file)
			}
		}
		resultErr = errors.Join(resultErr, err, unlockErr)
	}
	return removed, resultErr
}

// Clean 独占工作区后清理原生构建视图、暂存文件和 IDE 输出。发行包与共享缓存单独管理。
func Clean(ctx context.Context, root string) (resultErr error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	state := filepath.Join(root, ".kaede")
	if exists, err := platform.DirectoryExists(state); err != nil || !exists {
		return err
	}
	release, err := workspaceLease(ctx, root, platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	for _, name := range []string{"view", "work", "ide"} {
		if err := ctx.Err(); err != nil {
			return errors.Join(resultErr, err)
		}
		dir := filepath.Join(state, name)
		if exists, err := platform.DirectoryExists(dir); err != nil || !exists {
			resultErr = errors.Join(resultErr, err)
			continue
		}
		if name == "work" {
			if err := registry.RemoveCacheTree(filepath.Join(dir, "generated")); err != nil {
				resultErr = errors.Join(resultErr, err)
				continue
			}
		}
		resultErr = errors.Join(resultErr, platform.RemoveAll(dir))
	}
	return resultErr
}
