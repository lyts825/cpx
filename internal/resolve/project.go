// Package resolve 把工作区清单、注册表快照和选择条件解析为可重放的锁文件与构建依赖图。
// 更新锁文件时覆盖声明的求解矩阵，构建时只准备本次使用的目标和源码。
package resolve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// BuildCommit 在同一工作区写锁内发布求解结果和构建视图。传入 nil 只提交锁文件，
// 传入激活函数时由提交逻辑负责协调两者。
type BuildCommit func(activate func() error) error

// Options 将矩阵选择、锁文件策略和源码准备方式传给一次求解。
// HoldSource 接收释放函数，由构建方负责在最后一个使用者退出后释放源码保护。
type Options struct {
	Context     context.Context
	Target      string
	RegistryDir string
	CacheDir    string
	Profile     string
	Prebuilt    string
	// 允许本机 VS 处理未固定工具链的 Windows 工程。临时矩阵行不进入共享锁文件。
	LocalMSVC         bool
	CrossCompile      bool
	SourceFallbacks   map[string]bool
	Locked            bool
	Frozen            bool
	Offline           bool
	Fetch             bool
	Progress          func(registry.FetchProgress)
	Features          []string
	AllFeatures       bool
	NoDefaultFeatures bool
	Conditions        map[string]string
	WorkspacePackage  string
	// 只缩小构建图与待准备的输入集合。创建锁文件时仍要解出完整的工作区矩阵。
	SelectTarget    func(pkg, name, kind string) bool
	Upgrade         bool
	UpgradePackage  string
	UpgradePackages []string
	Report          *ResolutionReport
	HoldSource      func(release func() error)
	// 让原生命令在构建成功后再发布新锁，提交前会重新取得写锁并核对工作区输入。
	DeferLockWrite func(commit BuildCommit)
	// 即使重放旧锁或使用临时结果，也要在外部环境可见之前再次复核输入。
	GuardActivation   bool
	forgetPreferences map[string]bool
	allLockedTargets  bool
	previewLock       bool
}

// resolved 保存一个根目标和矩阵行的解。nodes 记录最终选择，
// state 记录促成这些选择的边和特性。
type resolved struct {
	job   job
	nodes map[packageKey]*choice
	state *solutionState
}

// projectAction 区分读取依赖图、准备构建输入和修改工作区的操作，供共用流程决定读写范围。
type projectAction int

// 同一条解析流程按操作决定是否准备源码、更新锁或修改依赖声明。
// 检查和元数据查询只读取工程状态。
const (
	buildProject projectAction = iota
	inspectProject
	metadataProject
	refreshProject
	addDependency
	removeDependency
)

// Project 解析当前主机和目标使用的依赖图，并为构建准备校验过的源码。
func Project(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, buildProject, dependencyMutation{})
}

// Fetch 按现有锁准备构建输入，不调用编译器或改写工程。
// 选择全部目标时必须使用锁中完整的选择条件，不能再叠加局部筛选。
func Fetch(root string, opt Options, all bool) ([]model.Graph, error) {
	if all && (opt.Target != "" || opt.hasRowSelection() || opt.WorkspacePackage != "" || opt.SelectTarget != nil) {
		return nil, fmt.Errorf("USAGE: --all-targets cannot be combined with a target, feature, condition or member selector")
	}
	opt.allLockedTargets = all
	opt.Locked = !opt.Frozen
	return Project(root, opt)
}

// Inspect 只读查看当前图。在线模式或显式要求取回对象时也会准备源码，工程清单和锁保持不变。
func Inspect(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, inspectProject, dependencyMutation{})
}

// Metadata 在查看依赖图时应用构建所用的预编译选择策略，供元数据命令解释实际输入。
func Metadata(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, metadataProject, dependencyMutation{})
}

// Refresh 处理工作区声明的完整矩阵，按连接策略准备缺少的对象并更新或核验锁。
func Refresh(root string, opt Options) error {
	_, err := run(root, opt, refreshProject, dependencyMutation{})
	return err
}

// PreviewLock 预览刷新后的锁，既不发布新锁或替换缓存引用，也不恢复待处理的工作区事务。
func PreviewLock(root string, opt Options) error {
	opt.previewLock = true
	return Refresh(root, opt)
}

// Add 用默认选项添加一个依赖，完整矩阵求解成功后再一并提交清单与锁文件。
func Add(root, spec string, opt Options) error {
	return AddDependency(root, spec, opt, DependencyOptions{})
}

// AddDependency 将单个依赖交给批量编辑入口，沿用成员选择和来源设置。
func AddDependency(root, spec string, opt Options, dep DependencyOptions) error {
	return AddDependencies(root, []string{spec}, opt, dep)
}

// AddDependencies 在一次工作区事务中加入所有请求。路径只能指向一个包，
// 只读或冻结模式无法同步更新锁文件，因此在编辑前拒绝。
func AddDependencies(root string, specs []string, opt Options, edit DependencyOptions) error {
	if opt.Locked || opt.Frozen {
		return fmt.Errorf("LOCK_INVALID: kaede add requires a writable lock file")
	}
	if len(specs) == 0 && edit.Path == "" {
		return fmt.Errorf("USAGE: kaede add requires at least one package or --path")
	}
	if len(specs) > 1 && edit.Path != "" {
		return fmt.Errorf("USAGE: --path can add only one dependency")
	}
	_, err := run(root, opt, addDependency, dependencyMutation{specs: specs, opt: edit})
	return err
}

// Remove 从指定成员的普通依赖中移除一个包，并刷新工作区锁。
func Remove(root, name string, opt Options, packageName string) error {
	return RemoveDependencies(root, []string{name}, opt, packageName)
}

// RemoveDependencies 批量删除同一成员的普通依赖，各项共享一次求解和提交。
func RemoveDependencies(root string, names []string, opt Options, pkg string) error {
	return RemoveDependenciesWithOptions(root, names, opt, DependencyOptions{Package: pkg})
}

// RemoveDependenciesWithOptions 根据选项选择普通或开发依赖表，
// 先确认请求非空并且允许更新锁文件。
func RemoveDependenciesWithOptions(root string, names []string, opt Options, edit DependencyOptions) error {
	if opt.Locked || opt.Frozen {
		return fmt.Errorf("LOCK_INVALID: kaede remove requires a writable lock file")
	}
	if len(names) == 0 {
		return fmt.Errorf("USAGE: kaede remove requires at least one dependency name")
	}
	_, err := run(root, opt, removeDependency, dependencyMutation{specs: names, opt: edit})
	return err
}

// run 在访问工作区前检查互斥选项。仅当求解期间输入发生变化时重新读取并求解，
// 最多额外重试两次，其他错误原样返回。
func run(root string, opt Options, action projectAction, mutation dependencyMutation) ([]model.Graph, error) {
	if opt.Context != nil {
		if err := opt.Context.Err(); err != nil {
			return nil, err
		}
	}
	if err := opt.validateRowSelection(); err != nil {
		return nil, err
	}
	if opt.Locked && opt.Frozen {
		return nil, fmt.Errorf("USAGE: --locked and --frozen cannot be combined")
	}
	if opt.Frozen && opt.Fetch {
		return nil, fmt.Errorf("USAGE: --frozen and --fetch cannot be combined; use --locked --fetch to retrieve pinned objects")
	}
	if opt.Offline && opt.Fetch {
		return nil, fmt.Errorf("USAGE: --offline and --fetch cannot be combined")
	}
	upgrades := upgradeTargets(opt)
	if opt.Upgrade || len(upgrades) != 0 {
		if action != refreshProject || opt.Locked || opt.Frozen || opt.Upgrade && len(upgrades) != 0 {
			return nil, fmt.Errorf("USAGE: choose either --upgrade or --upgrade-package with kaede lock without --locked or --frozen")
		}
		for _, pkg := range upgrades {
			if !model.ValidName(pkg) {
				return nil, fmt.Errorf("USAGE: invalid upgrade package name %q", pkg)
			}
		}
	}
	for attempt := 0; ; attempt++ {
		result, err := runOnce(root, opt, action, mutation)
		if !errors.Is(err, errWorkspaceChanged) || attempt >= 2 {
			return result, err
		}
	}
}

// runOnce 以同一份工作区快照完成一次求解。编辑结果先留在内存中，
// 核验依赖、源码和输入快照后才提交。只读查询或临时选择不能覆盖持久锁。
func runOnce(root string, opt Options, action projectAction, mutation dependencyMutation) ([]model.Graph, error) {
	started := time.Now()
	root, err := cleanPath(".", root)
	if err != nil {
		return nil, err
	}
	pinned := opt.Locked || opt.Frozen
	inspect := action == inspectProject || action == metadataProject
	consume := action == buildProject || inspect
	// 检查、预览和迁移预审都需要保留磁盘现状。临时选择也不能顺带恢复上次写入事务。
	readOnly := pinned || inspect || opt.previewLock || mutation.migration != nil && mutation.migration.apply == ""
	allowTemporary := consume && !pinned && opt.hasRowSelection()
	release, err := lockWorkspace(root, readOnly)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := checkTransaction(root, readOnly || allowTemporary); err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(root, "kaede.toml")
	lockPath := filepath.Join(root, "kaede.lock")
	beforeManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	beforeLock, err := readOptional(lockPath)
	if err != nil {
		return nil, err
	}
	rootManifest, err := model.ParseManifest(beforeManifest)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", manifestPath, err)
	}
	store, err := openRegistry(opt, rootManifest)
	if err != nil {
		return nil, err
	}
	var edit *manifestEdit
	if m := mutation.migration; m != nil {
		edit, err = m.edits(root, beforeManifest, beforeLock)
		if err != nil {
			return nil, err
		}
	} else if action == addDependency || action == removeDependency {
		edit, err = editDependency(root, beforeManifest, rootManifest.Overrides, store, mutation, action)
		if err != nil {
			return nil, err
		}
	}
	// 根清单和成员清单都可能有未写盘的编辑。加载时统一叠加，确保求解看到拟提交的内容。
	manifest := edit.rootData(beforeManifest)
	w, err := loadWorkspace(root, manifest, edit)
	if err != nil {
		return nil, err
	}
	oldLock, lockErr := parseLock(beforeLock)
	// 冻结模式不凭当前清单摘要直接判定过期，后面仍要核对锁定方案与可信元数据。
	if lockErr == nil && oldLock.ManifestSHA256 != w.hash && !opt.Frozen {
		lockErr = fmt.Errorf("LOCK_STALE: kaede.lock does not match resolution inputs; run kaede lock")
	}
	jobs := w.jobs
	temporary := false
	if opt.allLockedTargets {
		if lockErr != nil {
			return nil, lockErr
		}
		jobs, err = offlineJobs(w, oldLock)
		if err != nil {
			return nil, err
		}
	} else if consume {
		jobs, temporary, err = w.active(opt, allowTemporary)
		if err != nil {
			return nil, err
		}
		if action == buildProject && opt.SelectTarget != nil {
			jobs = slices.DeleteFunc(jobs, func(j job) bool {
				return !opt.SelectTarget(j.root.manifest.Package.Name, j.target.Name, j.target.Kind)
			})
		}
	} else if opt.hasRowSelection() {
		if _, _, err := w.active(opt, false); err != nil {
			return nil, err
		}
	}
	if !temporary && len(w.jobs) == 0 {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: the workspace has no applicable root target")
	}
	// 只有请求的每个任务都能在有效锁中找到时才自动重放。
	// 需要生成新锁时扩大到整个工作区，避免用一次局部构建覆盖其他矩阵行。
	replay := consume && !temporary && lockErr == nil && hasSolutions(oldLock, jobs)
	useLock := pinned || replay
	if useLock && lockErr != nil {
		return nil, lockErr
	}
	toResolve := w.jobs
	if useLock || inspect || temporary {
		toResolve = jobs
	}
	if edit != nil && len(edit.automatic) != 0 {
		preferred := make(map[string]bool, len(edit.automatic)+len(opt.forgetPreferences))
		maps.Copy(preferred, opt.forgetPreferences)
		for name := range edit.automatic {
			preferred[name] = true
		}
		opt.forgetPreferences = preferred
	}
	results, fresh, err := resolveJobs(w, store, toResolve, oldLock, useLock, opt)
	if err != nil {
		return nil, err
	}
	// 无版本的新增依赖先参与一次求解。把选出的版本推导成约束写回内存后，
	// 必须重载整个工作区并再次求解，确认这份可持久化的声明也有解。
	if edit != nil && len(edit.automatic) != 0 {
		if err := edit.pinSelectedVersions(w, store, results); err != nil {
			return nil, err
		}
		manifest = edit.rootData(beforeManifest)
		w, err = loadWorkspace(root, manifest, edit)
		if err != nil {
			return nil, err
		}
		results, fresh, err = resolveJobs(w, store, w.jobs, oldLock, false, opt)
		if err != nil {
			return nil, fmt.Errorf("VERSION_CONFLICT: inferred constraints failed for %s; specify explicit package constraints: %w", strings.Join(sortedKeys(edit.automatic), ", "), err)
		}
	}
	var holdPatchSource func(func() error)
	if action == buildProject {
		holdPatchSource = opt.HoldSource
	}
	patches, err := materializeResolvedPatches(w, results, fresh, holdPatchSource)
	if err != nil {
		return nil, err
	}
	var graphs []model.Graph
	// 求解成功只说明元数据相容。构建、迁移和部分锁定来源还需要准备实际内容，
	// 此处把求解范围与后续下载、解包范围分开。
	prepareSources := action == buildProject || mutation.migration != nil || store.OnlineEnabled() && !opt.Offline || opt.Fetch
	if pinned && !prepareSources {
		prepareSources = slices.ContainsFunc(fresh.Registries, func(pin registryLock) bool { return pin.Kind == registry.SparseKind }) ||
			slices.ContainsFunc(fresh.Packages, func(pin packageLock) bool { return pin.Kind == directKind })
	}
	activeResults := results
	if consume {
		activeResults = activeResolutions(results, jobs)
	}
	if prepareSources || pinned || action == metadataProject {
		selectNative := action == buildProject || action == metadataProject
		if err := w.preparePrebuilt(activeResults, holdPatchSource, fresh, useLock && oldLock != nil, patches, opt, selectNative); err != nil {
			return nil, err
		}
	}
	sources, err := prepareGraphSources(activeResults, patches, prepareSources, holdPatchSource)
	if err != nil {
		return nil, err
	}
	if consume {
		graphs = makeGraphs(activeResults, patches, sources, prepareSources, holdPatchSource != nil, fresh, useLock)
	}
	if m := mutation.migration; m != nil {
		body, err := marshalLock(fresh)
		if err != nil {
			return nil, err
		}
		if err := m.review(edit, beforeLock, body, oldLock, fresh); err != nil {
			return nil, err
		}
		if m.apply == "" {
			if err := unchanged(root, beforeManifest, beforeLock); err != nil {
				return nil, err
			}
			if err := edit.checkUnchanged(root); err != nil {
				return nil, err
			}
			return nil, confirmWorkspaceInputs(w, manifest, edit)
		}
	}
	// 区分预览、重放和写入三条路径。报告使用要发布或已重放的字节计算摘要，
	// 预览只比较差异，不能更新缓存中登记的工作区引用。
	lockChanged := false
	lockSnapshot := beforeLock
	if opt.previewLock {
		body, err := marshalLock(fresh)
		if err != nil {
			return nil, err
		}
		if err := unchanged(root, beforeManifest, beforeLock); err != nil {
			return nil, err
		}
		if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
			return nil, err
		}
		lockChanged = !bytes.Equal(beforeLock, body)
	} else if useLock {
		if err := store.RegisterWorkspaceReferences(root, oldLock.references(), nil); err != nil {
			return nil, fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
		}
	} else {
		if !readOnly && !temporary {
			body, err := marshalLock(fresh)
			if err != nil {
				return nil, err
			}
			lockChanged = !bytes.Equal(beforeLock, body)
			lockSnapshot = body
			// 在新锁可见前保护新旧两组缓存对象，避免切换期间被并发清理回收。
			register := func() error {
				if err := confirmDirectPorts(results); err != nil {
					return err
				}
				if err := store.RegisterWorkspaceReferences(root, oldLock.references(), fresh.references()); err != nil {
					return fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
				}
				return nil
			}
			deferWrite := action == buildProject && opt.DeferLockWrite != nil
			if !deferWrite {
				if err := register(); err != nil {
					return nil, err
				}
			}
			if err := unchanged(root, beforeManifest, beforeLock); err != nil {
				return nil, err
			}
			if err := edit.checkUnchanged(root); err != nil {
				return nil, err
			}
			if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
				return nil, err
			}
			// 需要构建时把提交权交给调用方。清单和锁同时变化时使用事务日志，
			// 只有锁变化时单文件原子替换即可。
			if deferWrite {
				opt.DeferLockWrite(deferredBuildLock(w, manifest, beforeLock, body, register))
			} else if edit != nil {
				if err := commitBoth(root, edit, beforeLock, body); err != nil {
					return nil, err
				}
			} else if lockChanged {
				if err := atomicWrite(lockPath, body); err != nil {
					return nil, err
				}
			}
		} else if oldLock != nil {
			if err := store.RegisterWorkspaceReferences(root, oldLock.references(), nil); err != nil {
				return nil, fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
			}
		}
	}
	// 没有新锁要写也可能有新环境要激活。传入相同的前后锁内容，保留对工作区的并发检查。
	if opt.GuardActivation && action == buildProject && opt.DeferLockWrite != nil && (useLock || readOnly || temporary) {
		opt.DeferLockWrite(deferredBuildLock(w, manifest, beforeLock, beforeLock, func() error { return confirmDirectPorts(results) }))
	}
	if opt.Report != nil {
		reportLock := fresh
		if useLock && oldLock != nil {
			reportLock = oldLock
		}
		*opt.Report = buildResolutionReport(oldLock, reportLock, lockChanged, useLock, time.Since(started))
		opt.Report.FetchAllowed = store.FetchAllowed()
		if lockSnapshot != nil {
			opt.Report.LockSHA256 = fmt.Sprintf("%x", sha256.Sum256(lockSnapshot))
		}
	}
	if readOnly || temporary || replay && len(w.manifest.Patches) != 0 {
		if err := unchanged(root, beforeManifest, beforeLock); err != nil {
			return nil, err
		}
		if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
			return nil, err
		}
		if err := checkTransaction(root, true); err != nil {
			return nil, err
		}
	}
	if action == refreshProject || edit != nil {
		return nil, nil
	}
	return graphs, nil
}

// confirmWorkspaceInputs 重读可能独立变化的成员和路径依赖，检查求解输入摘要，
// 并复核工作区补丁的实际内容。
func confirmWorkspaceInputs(w *workspace, manifest []byte, edit *manifestEdit) error {
	if len(w.locals) > 1 {
		current, err := loadWorkspace(w.root, manifest, edit)
		if err != nil || current.hash != w.hash {
			return errWorkspaceChanged
		}
	}
	return confirmWorkspacePatchFiles(w)
}

// registryCacheDir 依次采用调用方显式设置、KAEDE_CACHE_DIR 和系统默认目录。
func registryCacheDir(opt Options) (string, error) {
	cache := opt.CacheDir
	if cache == "" {
		if supplied := os.Getenv("KAEDE_CACHE_DIR"); supplied != "" {
			cache = supplied
		} else {
			return platform.DefaultCacheDir()
		}
	}
	return cache, nil
}

// openRegistry 分开控制刷新索引与取回对象。锁定模式可以补取已固定的内容，
// 离线和冻结模式都禁止取回。
func openRegistry(opt Options, manifest *model.Manifest) (*registry.Store, error) {
	cache, err := registryCacheDir(opt)
	if err != nil {
		return nil, err
	}
	ctx := opt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	policy := registry.FetchPolicy{
		Refresh: !opt.Offline && !opt.Locked && !opt.Frozen,
		Fetch:   !opt.Offline && !opt.Frozen,
	}
	// 即使禁止联网，仍需按本机信任配置核验已固定的签名证明。
	config, err := registry.LoadConfig(manifest)
	if err != nil {
		return nil, err
	}
	return registry.OpenWithConfig(ctx, cache, opt.RegistryDir, config, policy, opt.Progress)
}

// upgradeTargets 合并单值和多值升级请求，去掉空值和重复名称，保留首次出现的顺序。
func upgradeTargets(opt Options) []string {
	var targets []string
	if opt.UpgradePackage != "" {
		targets = append(targets, opt.UpgradePackage)
	}
	for _, name := range opt.UpgradePackages {
		if name != "" && !slices.Contains(targets, name) {
			targets = append(targets, name)
		}
	}
	return targets
}

// hasSolutions 检查旧锁是否覆盖全部请求任务。只要缺少一个选择组合，
// 自动重放就不能代替重新求解。
func hasSolutions(old *lockFile, jobs []job) bool {
	for _, j := range jobs {
		if old.matching(j) == nil {
			return false
		}
	}
	return true
}

// resolveJobs 为各任务独立求解，同时复用快照、配方和直连包缓存。
// 最终按包身份汇总内容摘要，按矩阵行分别记录边和特性。
func resolveJobs(w *workspace, store *registry.Store, jobs []job, old *lockFile, locked bool, opt Options) ([]resolved, *lockFile, error) {
	w.sdkHold = opt.HoldSource
	var results []resolved
	next := &lockFile{Format: lockFormat, ManifestSHA256: w.hash}
	snapshots := make(map[string]*registry.Snapshot)
	recipes := make(map[string]*registry.Recipe)
	directs := make(map[string]*registry.DirectPackage)
	packages := make(map[string]packageLock)
	registries := make(map[string]registryLock)
	upgradeSet := make(map[string]bool)
	for _, name := range upgradeTargets(opt) {
		upgradeSet[name] = true
	}
	upgradedFound := make(map[string]bool, len(upgradeSet))
	for _, j := range jobs {
		s := &solver{workspace: w, store: store, job: j, snapshots: snapshots, recipes: recipes, directs: directs, previous: old, upgradePackages: upgradeSet}
		previous := old.matching(j)
		if locked {
			if previous == nil {
				return nil, nil, fmt.Errorf("LOCK_SOLUTION_MISSING: %s host=%s target=%s features=%v conditions=%v; run kaede lock", j.domain, j.row.Host, j.row.Target, j.row.RootFeatures, j.row.Conditions)
			}
			s.pinned = old
		}
		// 普通刷新尽量保留上次的选择。定向升级和自动推导新约束时只取消相关包的偏好，
		// 锁定模式的强制约束另由 pinned 实施。
		if !opt.Upgrade {
			s.preferred = previous.preferences()
			for key := range s.preferred {
				if upgradeSet[key.name] || opt.forgetPreferences[key.name] {
					delete(s.preferred, key)
				}
			}
		}
		nodes, state, err := s.solve()
		if err != nil {
			return nil, nil, err
		}
		// 从验证过的配方重新生成依赖边，防止锁中版本未变但特性、组件或依赖关系已被改写。
		solution := lockedSolution(j, nodes, state)
		if locked && !solution.equal(*previous) {
			return nil, nil, fmt.Errorf("LOCK_INVALID: %s host=%s target=%s dependency edges, features or components differ from verified metadata", j.domain, j.row.Host, j.row.Target)
		}
		for key, c := range nodes {
			if c.direct != nil {
				packages[c.id] = fromDirectChoice(c)
				continue
			}
			if c.snapshot == nil {
				continue
			}
			if upgradeSet[c.versionRecord.Name] {
				upgradedFound[c.versionRecord.Name] = true
			}
			workspacePatches := w.manifest.Patches[patchPackage(c)]
			if c.manifest.Build.Driver == "prebuilt" && len(workspacePatches) != 0 {
				return nil, nil, fmt.Errorf("PATCH_UNSUPPORTED: prebuilt SDK %s cannot be changed by a workspace source patch", c.id)
			}
			record := fromChoice(c, workspacePatches)
			record.Artifacts = packages[c.id].Artifacts
			// 原生配方在构建时才按配置选择可用变体，因此须保留全部候选的摘要。
			// 纯预编译配方则跨矩阵行汇总已经选中的变体。
			if c.manifest.Build.Driver == "native" && len(c.manifest.Artifacts) != 0 {
				record.Artifacts = make([]registry.ArtifactReference, 0, len(c.manifest.Artifacts))
				for i := range c.manifest.Artifacts {
					record.Artifacts = append(record.Artifacts, registry.ArtifactPin(&c.manifest.Artifacts[i]))
				}
				slices.SortFunc(record.Artifacts, func(a, b registry.ArtifactReference) int { return strings.Compare(a.Variant, b.Variant) })
			}
			if variant := state.artifacts[key]; variant != nil {
				pin := registry.ArtifactPin(variant)
				if !slices.Contains(record.Artifacts, pin) {
					record.Artifacts = append(record.Artifacts, pin)
				}
				if locked && (old.pkg(c.id) == nil || !slices.Contains(old.pkg(c.id).Artifacts, pin)) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s prebuilt variant differs from its locked object digests", c.id)
				}
			}
			// 对照快照与配方逐项核验锁记录。补丁后的树摘要留到真正应用补丁后再比较。
			if locked {
				prior := old.pkg(c.id)
				if prior == nil || !prior.matches(c.versionRecord) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s has no package record matching the verified registry snapshot", c.id)
				}
				if c.manifest.Build.Driver == "native" && !slices.Equal(prior.Artifacts, record.Artifacts) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s native artifact pins differ from the verified recipe", c.id)
				}
				if !slices.Equal(prior.SourceFiles, record.SourceFiles) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s source-files differ from verified recipe %s", c.id, record.PortTreeSHA256)
				}
				if !slices.Equal(prior.PatchSHA256, record.PatchSHA256) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s patch hashes differ from the verified recipe %s and workspace patch declarations", c.id, record.PortTreeSHA256)
				}
				if prior.OverlaySHA256 != record.OverlaySHA256 {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s overlay hash differs from the verified recipe %s", c.id, record.PortTreeSHA256)
				}
				record.EffectiveSourceTreeSHA256 = prior.EffectiveSourceTreeSHA256
			}
			packages[c.id] = record
			registries[c.snapshot.Name] = registryLock{
				Name: c.snapshot.Name, Kind: c.snapshot.Kind, SHA256: c.snapshot.SHA256, Signed: c.snapshot.Signed,
			}
		}
		next.Solutions = append(next.Solutions, solution)
		results = append(results, resolved{j, nodes, state})
	}
	for _, name := range upgradeTargets(opt) {
		if !upgradedFound[name] {
			return nil, nil, fmt.Errorf("USAGE: workspace resolutions have no registry dependency named %q", name)
		}
	}
	// 按稳定顺序输出映射中的对象和变体，避免仅因遍历次序变化就重写锁文件。
	for _, key := range sortedKeys(registries) {
		next.Registries = append(next.Registries, registries[key])
	}
	for _, key := range sortedKeys(packages) {
		p := packages[key]
		slices.SortFunc(p.Artifacts, func(a, b registry.ArtifactReference) int { return strings.Compare(a.Variant, b.Variant) })
		next.Packages = append(next.Packages, p)
	}
	return results, next, nil
}

// activeResolutions 按根目标所属的求解域和完整选择条件，
// 从工作区全部结果中筛出当前需要的图。
func activeResolutions(results []resolved, jobs []job) []resolved {
	type jobKey struct{ domain, selector string }
	selected := make(map[jobKey]bool, len(jobs))
	for _, j := range jobs {
		selected[jobKey{j.domain, selector(j)}] = true
	}
	var active []resolved
	for _, result := range results {
		if j := result.job; selected[jobKey{j.domain, selector(j)}] {
			active = append(active, result)
		}
	}
	return active
}

// prepareGraphSources 按源码对象标识合并跨图的重复请求。
// 已单独处理的补丁树、SDK 和本地包无需再次展开。
func prepareGraphSources(resolvedJobs []resolved, patches map[string]appliedPatch, prepare bool, holdSource func(func() error)) (map[string]*graphSource, error) {
	if !prepare {
		return nil, nil
	}
	byDigest := make(map[string]*graphSource)
	var sources []*graphSource
	for _, result := range resolvedJobs {
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			if c.snapshot == nil && c.direct == nil || patches[c.id].info != nil || c.manifest.Build.Driver == "prebuilt" || result.state.prebuilt[key] != nil {
				continue
			}
			digest := c.sourceObjectKey()
			if byDigest[digest] != nil {
				continue
			}
			source := &graphSource{choice: c, job: result.job, path: result.state.paths[key]}
			byDigest[digest] = source
			sources = append(sources, source)
		}
	}
	if err := materializeGraphSources(sources, holdSource); err != nil {
		return nil, err
	}
	return byDigest, nil
}

// makeGraphs 把求解器内部的选择转换成构建节点，保留边的原始请求与覆盖信息。
// 节点目录按本地包、已验证的 SDK、补丁结果或展开的源码填写。
func makeGraphs(resolvedJobs []resolved, patches map[string]appliedPatch, sources map[string]*graphSource, materialized, held bool, closure *lockFile, existing bool) []model.Graph {
	var graphs []model.Graph
	for _, result := range resolvedJobs {
		j := result.job
		graph := model.Graph{
			Root: j.root.id, TargetName: j.target.Name,
			Host: j.row.Host, Target: j.row.Target, Conditions: j.row.Conditions,
			Nodes: make(map[string]*model.Node),
		}
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			dir, sourceTreeSHA256 := "", ""
			prebuilt := c.prefix
			if prepared := result.state.prebuilt[key]; prepared != nil {
				prebuilt = prepared
			}
			patch := patches[c.id]
			if c.local != nil {
				dir = c.local.dir
			} else if prebuilt != nil {
				dir = prebuilt.Root
			} else if patch.info != nil {
				sourceTreeSHA256 = patch.info.EffectiveTreeSHA256
				if materialized {
					dir = patch.dir
				}
			} else if source := sources[c.sourceObjectKey()]; source != nil {
				dir = source.dir
				sourceTreeSHA256 = c.versionRecord.SourceTreeSHA256
				if c.direct != nil {
					sourceTreeSHA256 = c.direct.Pin.SourceTreeSHA256
					if effective := c.direct.Pin.PatchedTreeSHA256; effective != "" {
						sourceTreeSHA256 = effective
						patch.info = &model.SourcePatches{
							SHA256: c.manifest.Source.Patches, OverlaySHA256: c.direct.Pin.OverlaySHA256,
							OriginalTreeSHA256: c.direct.Pin.SourceTreeSHA256, EffectiveTreeSHA256: effective,
						}
					}
				}
			}
			// 摘要证明曾经校验过内容。Windows 还需在整个使用期持有保护句柄，
			// 才能把树标为不可变并允许后续步骤复用验证结果。
			id := c.nodeID(key)
			node := &model.Node{ID: id, Dir: dir, Manifest: c.graphManifest(),
				Features: result.state.features[key], SourceTreeSHA256: sourceTreeSHA256, SourcePatches: patch.info,
				WorkspaceMember:     c.local != nil && strings.HasPrefix(c.local.id, "workspace:"),
				Prebuilt:            prebuilt,
				NativeSourcePinned:  existing && c.snapshot != nil && c.manifest.Build.Driver == "native" && sourceArchivePinned(closure, c.id),
				SourceTreeImmutable: materialized && sourceTreeSHA256 != "" && (runtime.GOOS != "windows" || held)}
			for _, edge := range result.state.edges[key] {
				node.Deps = append(node.Deps, model.Edge{
					ID: result.nodes[edge.child].nodeID(edge.child), Name: edge.alias,
					Context: edge.child.context, Public: edge.public, Dev: edge.dev, BuildOnly: edge.buildOnly, Features: edge.features, Components: edge.components,
					Request: edge.original, Override: edge.override,
				})
			}
			graph.Nodes[id] = node
		}
		graphs = append(graphs, graph)
	}
	slices.SortFunc(graphs, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(a.TargetName, b.TargetName)
	})
	return graphs
}

// graphSource 由一个工作协程独占写入目录、错误和释放函数，保留首次引用的位置用于汇总诊断。
type graphSource struct {
	choice  *choice
	job     job
	path    string
	dir     string
	release func() error
	err     error
}

// materializeGraphSources 有界并发地展开和验证源码。工作协程只更新各自的记录，
// 全部完成后按原顺序报告错误并统一转交或释放保护句柄。
func materializeGraphSources(sources []*graphSource, holdSource func(func() error)) error {
	verify := func(source *graphSource) {
		var hold func(func() error)
		if holdSource != nil {
			hold = func(release func() error) { source.release = release }
		}
		c := source.choice
		if c.direct != nil {
			source.dir, source.err = c.direct.Materialize(hold)
		} else {
			source.dir, source.err = c.snapshot.MaterializeResolved(c.recipe, hold)
		}
	}
	workers := min(4, runtime.GOMAXPROCS(0), len(sources))
	if workers <= 1 {
		for _, source := range sources {
			verify(source)
		}
	} else {
		queue := make(chan *graphSource, len(sources))
		for _, source := range sources {
			queue <- source
		}
		close(queue)
		var group sync.WaitGroup
		for range workers {
			group.Go(func() {
				for source := range queue {
					verify(source)
				}
			})
		}
		group.Wait()
	}
	var failures []error
	for _, source := range sources {
		if source.err != nil {
			j := source.job
			failures = append(failures, fmt.Errorf("%s (host=%s target=%s): %s: %w", j.domain, j.row.Host, j.row.Target, source.path, source.err))
		}
	}
	// 任一对象失败时整批结果都不可交给构建方，已成功取得的句柄也要在这里释放。
	if len(failures) > 0 {
		for _, opened := range sources {
			if opened.release != nil {
				failures = append(failures, opened.release())
			}
		}
		return errors.Join(failures...)
	}
	for _, source := range sources {
		if source.release != nil {
			holdSource(source.release)
		}
	}
	return nil
}
