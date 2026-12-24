package actioncache

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// errUntracked 表示现有证据不足以完整跟踪输入，是否允许无缓存执行由调用方的策略决定。
var errUntracked = errors.New("input discovery cannot be verified")

// treeEntry 记录影响头文件查找的目录项名称、类型和链接关系。
// 具体文件内容由实际依赖列表另行校验。
type treeEntry struct {
	Name     string
	Type     string
	Link     string
	Resolved string
}

// treeState 保存一次搜索目录遍历的结果。普通目录项与工程管理文件分别计算摘要，
// 让只有实际查询管理文件的动作才依赖后者。
type treeState struct {
	Management string
	Digest     string
	Resolved   string
	Links      []treeLink
	Err        error
}

// treeLink 同时保存链接所在位置及待验证的目标，便于按当前动作允许访问的目录重新判定。
type treeLink struct {
	Path   string
	Target string
}

// treeRead 是一批并发请求共享的目录读取，写入 state 后关闭 done 通知所有等待方。
type treeRead struct {
	done  chan struct{}
	state treeState
}

// rootSnapshot 让同一目录的读取串行执行。latest 可供普通查询复用，
// pending 收集要求下一批重新读取的请求。
type rootSnapshot struct {
	latest  *treeRead
	pending *treeRead
	reading bool
}

// SearchSnapshot 只在一次构建内共享目录名快照。多个复核请求可以合并，
// 但要等参与本批的调用方都到达验证点后再读取目录，避免用过早的扫描结果证明输入未变。
type SearchSnapshot struct {
	headers      *HeaderCache
	mu           sync.Mutex
	trees        map[string]*rootSnapshot
	preprocessor sync.Map
	ppOnce       sync.Once
	ppSlots      chan struct{}
	traversals   sync.Map
}

// inputValidation 保存一个已准备动作及其重试共用的验证状态，
// 包含路径绑定、已证明的读取列表和需复查的目录遍历。
type inputValidation struct {
	managementNames  string
	managementLookup bool
	bound            map[string]dependencyPath
	proven           []fileInput
	traversals       []localTraversal
	excluded         []string
	dirs             map[string]headerDirectory
}

// dependencyPath 将依赖的逻辑名和本次访问的物理路径绑定。
// 不可变文件额外以树摘要和树内路径标识。
type dependencyPath struct {
	physical     string
	logical      string
	immutableKey string
}

// dependencyRead 为预处理检查保留本次计算摘要时读取的同一份字节，
// 避免两次读取跨越文件变化。
type dependencyRead struct {
	path dependencyPath
	data []byte
}

// NewSearchSnapshot 建立一次构建独享的空快照，目录批次与并发扫描资源在首次使用时分配。
func NewSearchSnapshot() *SearchSnapshot {
	return &SearchSnapshot{}
}

// actionPath 相对于工作区解析非绝对路径，并统一清理路径分量，供后续身份比较。
func actionPath(workspace, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	return filepath.Clean(path)
}

// pathID 生成宿主文件名比较键。Windows 忽略大小写，其他平台保留原始拼写。
func pathID(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// under 判断清理后的绝对路径是否落在指定根下，前缀匹配必须止于目录分隔符或路径末尾。
func under(root, path string) bool {
	// 常见路径直接比较前缀。非 ASCII 字符折叠大小写后字节数可能变化，
	// Windows 上遇到这种情况再用相对路径判断。
	if len(path) >= len(root) && root != "" {
		prefix := path[:len(root)]
		if prefix == root || runtime.GOOS == "windows" && strings.EqualFold(prefix, root) {
			return len(path) == len(root) || root[len(root)-1] == os.PathSeparator || path[len(root)] == os.PathSeparator
		}
	}
	if runtime.GOOS == "windows" && (strings.IndexFunc(root, nonASCII) >= 0 || strings.IndexFunc(path, nonASCII) >= 0) {
		relative, err := filepath.Rel(pathID(root), pathID(path))
		return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
	}
	return false
}

// nonASCII 标识大小写折叠时不能假设字节数固定的字符。
func nonASCII(r rune) bool { return r > 127 }

// immutable 判断文件能否由调用方已验证的整棵只读树覆盖。
func immutable(a Action, path string) bool {
	for _, root := range a.ImmutableRoots {
		if under(root.Path, path) {
			return true
		}
	}
	return false
}

// reserved 判断路径是否落入默认排除的工程管理区或工作区内的缓存目录。
func reserved(a Action, path string) bool {
	for _, excluded := range excludedPaths(a) {
		if under(excluded, path) {
			return true
		}
	}
	return false
}

// excludedPaths 缓存本次动作的排除列表，
// 防止搜索工作区时把版本管理、临时构建和缓存文件当作输入。
func excludedPaths(a Action) []string {
	if a.inputState != nil && a.inputState.excluded != nil {
		return a.inputState.excluded
	}
	paths := []string{filepath.Join(a.Workspace, ".git"), filepath.Join(a.Workspace, ".kaede")}
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) && under(a.Workspace, a.CacheDir) {
		paths = append(paths, a.CacheDir)
	}
	if a.inputState != nil {
		a.inputState.excluded = paths
	}
	return paths
}

// mutable 只接受处于可跟踪搜索根中的可变路径。保留区必须被明确列为搜索根，
// 单纯搜索外层工作区不能隐式纳入它。
func mutable(a Action, path string) bool {
	for _, root := range a.SearchRoots {
		if under(root, path) && (!reserved(a, path) || reserved(a, root)) {
			return true
		}
	}
	return false
}

// searchRoots 按原顺序去重搜索根，然后补入尚未覆盖的源文件目录。
// 带引号的包含指令可能先在源文件旁查找，即使该目录没有写进编译参数。
func searchRoots(a Action) []string {
	var roots []string
	seen := make(map[string]bool)
	for _, root := range a.SearchRoots {
		path := actionPath(a.Workspace, root)
		if !seen[pathID(path)] {
			roots = append(roots, path)
			seen[pathID(path)] = true
		}
	}
	for _, input := range a.Inputs {
		if input.Kind != "source" {
			continue
		}
		dir := filepath.Dir(input.Path)
		if !slices.ContainsFunc(roots, func(root string) bool {
			return under(root, dir) && (!reserved(a, dir) || reserved(a, root))
		}) {
			roots = append(roots, dir)
		}
	}
	return roots
}

// declaredBase 构造无需读文件即可确定的键字段。不可变目录使用已核验的树摘要，
// 输出只记录基本名，避免暂存位置影响动作身份。
func declaredBase(a Action) baseKey {
	base := baseKey{
		Workspace: a.logicalPath(a.Workspace), Directory: a.logicalPath(a.Directory), Kind: a.Kind, ToolID: a.ToolID,
		Args: a.keyArguments(), Environment: a.keyEnvironment(), Features: a.Features, Settings: a.Settings,
	}
	for _, root := range a.ImmutableRoots {
		base.ImmutableRoots = append(base.ImmutableRoots, rootInput{Path: a.logicalPath(root.Path), Digest: root.Digest})
	}
	for _, out := range a.Outputs {
		base.OutputNames = append(base.OutputNames, filepath.Base(out))
	}
	return base
}

// readBase 读取声明输入的实际摘要，核对调用方给出的预期值。
// 有扫描步骤时还记录搜索目录的名称快照，以识别新增头文件遮蔽旧结果的情况。
func readBase(a Action, fresh bool) (baseKey, error) {
	base := declaredBase(a)
	for _, input := range a.Inputs {
		if a.Scan != nil && input.Kind == "source" {
			if err := verifyDepfilePath(input.Path); err != nil {
				return base, err
			}
		}
		path := input.LogicalPath
		if path == "" {
			path = a.logicalPath(input.Path)
		} else if filepath.IsAbs(path) {
			path = a.logicalPath(path)
		}
		digest, err := a.inputDigest(input)
		if err != nil {
			return base, fmt.Errorf("hash %s input %s: %w", input.Kind, input.Path, err)
		}
		if input.ExpectedSHA256 != "" && digest != digestPrefix+input.ExpectedSHA256 {
			return base, fmt.Errorf("%w: audited input %s changed", errUntracked, input.Path)
		}
		base.Inputs = append(base.Inputs, fileInput{Path: path, Kind: input.Kind, Digest: digest})
	}
	if a.Scan != nil {
		if err := verifyDepfilePath(a.Directory); err != nil {
			return base, err
		}
		for _, root := range a.ImmutableRoots {
			if err := verifyDepfilePath(root.Path); err != nil {
				return base, err
			}
		}
		var names []rootInput
		for _, root := range a.SearchRoots {
			digest, management, err := rootDigest(a, root, fresh)
			if err != nil {
				return base, err
			}
			// 工程管理文件另存一组名称摘要，等预处理检查发现相关查找时再纳入依赖证据。
			if management != "" {
				names = append(names, rootInput{Path: a.logicalPath(root), Digest: management})
			}
			base.SearchRoots = append(base.SearchRoots, rootInput{Path: a.logicalPath(root), Digest: digest})
		}
		a.inputState.managementNames = fingerprint("workspace-metadata/v1", names)
	}
	return base, nil
}

// rootDigest 在相同工作区、缓存目录和不可变根配置下共享目录枚举结果，
// 每个动作仍需单独核对解析后的路径是否落在自己的跟踪范围内。
func rootDigest(a Action, root string, fresh bool) (string, string, error) {
	validate := func(state treeState) (string, string, error) {
		digest, err := validateTree(a, root, state)
		return digest, state.Management, err
	}
	if a.Snapshot == nil || immutable(a, root) {
		return validate(readTree(a, root))
	}
	key := fingerprint("directory-view/v1", struct {
		Workspace string
		CacheDir  string
		Root      string
		Immutable []ImmutableRoot
	}{a.Workspace, a.CacheDir, root, a.ImmutableRoots})
	state := a.Snapshot.read(key, fresh, func() treeState { return readTree(a, root) })
	return validate(state)
}

// read 普通查询可等待或复用最近一批。强制复核只加入尚未开始的批次，
// 避免在检查点之后仍然拿到检查点之前枚举的目录。
func (s *SearchSnapshot) read(key string, fresh bool, inspect func() treeState) treeState {
	s.mu.Lock()
	if s.trees == nil {
		s.trees = make(map[string]*rootSnapshot)
	}
	root := s.trees[key]
	if root == nil {
		root = &rootSnapshot{}
		s.trees[key] = root
	}
	if batch := root.latest; batch != nil && !fresh {
		s.mu.Unlock()
		<-batch.done
		return batch.state
	}
	batch := root.pending
	if batch == nil {
		batch = &treeRead{done: make(chan struct{})}
		root.pending = batch
	}
	if root.latest == nil {
		root.latest = batch
	}
	if !root.reading {
		root.reading = true
		go s.readBatches(root, inspect)
	}
	s.mu.Unlock()
	<-batch.done
	return batch.state
}

// readBatches 对一个根逐批读取。锁内只切换请求批次和发布结果，耗时的目录遍历在锁外执行。
func (s *SearchSnapshot) readBatches(root *rootSnapshot, inspect func() treeState) {
	for {
		s.mu.Lock()
		batch := root.pending
		root.pending = nil
		if batch == nil {
			root.reading = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()

		// 遍历期间到达的复核请求可能晚于某个目录的枚举时刻，必须等下一批。
		batch.state = inspect()
		s.mu.Lock()
		if batch.state.Err == nil {
			root.latest = batch
		} else if root.latest == batch {
			root.latest = root.pending
		}
		close(batch.done)
		s.mu.Unlock()
	}
}

// validateTree 对搜索根和链接的真实位置补做边界检查，
// 任何跳出跟踪范围的目标都会使快照失效。
func validateTree(a Action, root string, state treeState) (string, error) {
	if state.Err != nil {
		return "", state.Err
	}
	if state.Resolved != "" && pathID(state.Resolved) != pathID(root) && !immutable(a, state.Resolved) && !mutable(a, state.Resolved) {
		return "", fmt.Errorf("%w: include root %s resolves outside tracked trees", errUntracked, root)
	}
	for _, link := range state.Links {
		if !immutable(a, link.Target) && !mutable(a, link.Target) {
			return "", fmt.Errorf("%w: include link %s points outside tracked trees", errUntracked, link.Path)
		}
	}
	return state.Digest, nil
}

// managementFile 识别通常与编译无关的工程管理文件。若宏、包含指令或存在性检查引用了它们，
// 即使文件不存在，也要跟踪这组名称的变化。
func managementFile(name string) bool {
	switch strings.ToLower(name) {
	case "kaede.lock", "kaede.toml", "kaede-toolchain.toml", ".gitignore", ".gitattributes", ".editorconfig", "readme.md", "changelog.md", "project_status.md", "design.md", "agents.md":
		return true
	}
	return false
}

// noteManagementLookup 标记动作是否依赖工程管理文件。Windows 短文件名可能隐藏实际名称，
// 遇到波浪号时保守处理。
func (a Action) noteManagementLookup(name string) {
	if a.inputState != nil && !a.inputState.managementLookup &&
		(managementFile(filepath.Base(name)) || runtime.GOOS == "windows" && strings.Contains(name, "~")) {
		a.inputState.managementLookup = true
	}
}

// readTree 枚举会改变头文件选择的目录项。缺失目录与空目录分别表示，
// 不可变根已有整体摘要，普通文件只记名称和类型，链接另记原目标及解析结果。
func readTree(a Action, root string) treeState {
	var entries []treeEntry
	var management []string
	if err := verifyDepfilePath(root); err != nil {
		return treeState{Err: err}
	}
	if immutable(a, root) {
		return treeState{Digest: "immutable"}
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return treeState{Digest: "missing"}
	} else if err != nil {
		return treeState{Err: fmt.Errorf("inspect include root %s: %w", root, err)}
	}
	// WalkDir 不会沿搜索根的链接遍历。解析后的目标必须另有搜索根覆盖，或属于不可变树。
	resolved, err := resolvePath(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return treeState{Err: fmt.Errorf("resolve include root %s: %w", root, err)}
	}
	state := treeState{Resolved: resolved}
	err = filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != root && (immutable(a, path) || (reserved(a, path) && !reserved(a, root))) {
			if item.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := verifyDepfilePath(item.Name()); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := treeEntry{Name: filepath.ToSlash(rel)}
		switch {
		case item.IsDir():
			entry.Type = "directory"
		case item.Type().IsRegular():
			if managementFile(item.Name()) && pathID(filepath.Dir(path)) == pathID(a.Workspace) {
				management = append(management, entry.Name)
				return nil
			}
			entry.Type = "file"
		case item.Type()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && item.Type()&os.ModeIrregular != 0):
			entry.Type = "link"
			entry.Link, err = os.Readlink(path)
			if err != nil {
				if errors.Is(err, os.ErrPermission) {
					return err
				}
				return fmt.Errorf("%w: cannot resolve include link %s (%v)", errUntracked, path, err)
			}
			target := actionPath(filepath.Dir(path), entry.Link)
			// 同时登记链接直接指向的位置和最终解析位置，防止多级跳转绕过搜索范围检查。
			state.Links = append(state.Links, treeLink{Path: path, Target: target})
			if filepath.IsAbs(entry.Link) && cleanArgumentPath(entry.Link) {
				entry.Link = a.logicalPath(entry.Link)
			}
			resolvedTarget, err := resolvePath(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: cannot verify include link %s (%v)", errUntracked, path, err)
			}
			if resolvedTarget != "" {
				state.Links = append(state.Links, treeLink{Path: path, Target: resolvedTarget})
				entry.Resolved = a.logicalPath(resolvedTarget)
			}
		default:
			return fmt.Errorf("%w: special file %s in include tree", errUntracked, path)
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return treeState{Err: fmt.Errorf("enumerate include root %s: %w", root, err)}
	}
	logicalResolved := ""
	if state.Resolved != "" {
		logicalResolved = a.logicalPath(state.Resolved)
	}
	if len(management) != 0 {
		state.Management = fingerprint("management-entries/v1", management)
	}
	state.Digest = fingerprint("directory-entries/v3", struct {
		Resolved string
		Entries  []treeEntry
	}{logicalResolved, entries})
	return state
}

// errDepfile 表示工具未给出可解释的单目标依赖文件，不能把缺失的依赖证据当作空列表。
var errDepfile = errors.New("dependency file is unavailable or unsupported")

// readDependencies 读取扫描或真实编译生成的依赖文件，
// 验证路径往返映射、源码覆盖和预处理查找范围。
// 结果中的文件顺序用于比较扫描与编译是否观察到同一组输入。
func readDependencies(a Action, depfile string) ([]fileInput, error) {
	data, err := os.ReadFile(depfile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", errUntracked, errDepfile)
		}
		return nil, err
	}
	paths, err := parseDepfile(string(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUntracked, err)
	}
	seen := make(map[string]bool)
	declaredModules := make(map[string]bool)
	for _, input := range a.Inputs {
		if input.Kind == "module-bmi" {
			declaredModules[pathID(input.Path)] = true
		}
	}
	var files []fileInput
	var reads []dependencyRead
	allowMissing := a.MissingDepfileTarget != "" && strings.HasPrefix(string(data), a.MissingDepfileTarget+":")
	for _, path := range paths {
		if allowMissing && !filepath.IsAbs(path) {
			if !filepath.IsLocal(path) || filepath.Clean(path) == "." {
				return nil, fmt.Errorf("%w: unsupported missing dependency %q", errUntracked, path)
			}
			// 只有约定的 -MG 探测使用相对名称表示未找到的头文件。
			// 不存在的事实由搜索目录快照证明，不能尝试把它当作实际文件打开。
			a.noteManagementLookup(path)
			continue
		}
		path = actionPath(a.Directory, path)
		if seen[pathID(path)] {
			continue
		}
		seen[pathID(path)] = true
		// 部分 Clang 版本会把已导入的模块文件也写入依赖表。显式模块输入已经计入键，无需重复跟踪。
		if declaredModules[pathID(path)] {
			continue
		}
		logical := a.logicalPath(path)
		rebound, ok := a.physicalPath(logical)
		if !ok || pathID(rebound) != pathID(path) {
			return nil, fmt.Errorf("%w: depfile path %s cannot be rebound to its original root", errUntracked, path)
		}
		binding := bindDependency(a, path, logical)
		state, data, err := dependency(a, binding)
		if err != nil {
			return nil, err
		}
		files = append(files, state)
		reads = append(reads, dependencyRead{path: binding, data: data})
	}
	// 依赖表若漏掉声明的源文件，即使其他条目都可读，也不能据此证明本次扫描完整。
	for _, input := range a.Inputs {
		if input.Kind == "source" && !seen[pathID(input.Path)] {
			return nil, fmt.Errorf("%w: depfile omitted source %s", errUntracked, input.Path)
		}
	}
	if err := verifyDependencySpellings(a, files, reads); err != nil {
		return nil, err
	}
	if a.inputState != nil && a.inputState.managementLookup {
		files = append(files, fileInput{Path: "@workspace-metadata", Kind: "lookup", Digest: a.inputState.managementNames})
	}
	return files, nil
}

// bindDependency 缓存已还原的路径。不可变输入以树摘要和相对路径区分，
// 同一份工具链搬迁后仍可共享词法结果。
func bindDependency(a Action, path, logical string) dependencyPath {
	binding := dependencyPath{physical: path, logical: logical}
	for _, root := range a.ImmutableRoots {
		if under(root.Path, path) {
			relative, _ := filepath.Rel(root.Path, path)
			binding.immutableKey = root.Digest + "\x00" + pathID(relative)
			break
		}
	}
	if a.inputState != nil {
		if a.inputState.bound == nil {
			a.inputState.bound = make(map[string]dependencyPath)
		}
		a.inputState.bound[logical] = binding
	}
	return binding
}

// dependency 不可变输入由整棵树的已验证身份覆盖。可变输入则需检查文件类型、解析后的位置，
// 并从同一个已打开的文件中取得字节与摘要。
func dependency(a Action, binding dependencyPath) (fileInput, []byte, error) {
	path := binding.physical
	a.noteManagementLookup(path)
	result := fileInput{Path: binding.logical, Kind: "header"}
	if binding.immutableKey != "" {
		result.Kind, result.Digest = "immutable", "verified-tree"
		return result, nil, nil
	}
	if !mutable(a, path) {
		return result, nil, fmt.Errorf("%w: depfile path %s lies outside tracked trees", errUntracked, path)
	}
	file, err := openDependency(path)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	if !stat.Mode().IsRegular() {
		return result, nil, fmt.Errorf("%w: dependency %s is not a regular file", errUntracked, path)
	}
	resolved, err := resolveOpenPath(file, stat)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	if path != resolved && !mutable(a, resolved) && !immutable(a, resolved) {
		return result, nil, fmt.Errorf("%w: depfile path %s lies outside tracked trees", errUntracked, path)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	// 读取期间路径可能已被替换。句柄内的字节可读，不代表原文件名仍指向这个文件。
	if err := verifyDependencyPath(file, stat); err != nil {
		return result, nil, dependencyError(path, err)
	}
	result.Digest = bytesDigest(data)
	return result, data, nil
}

// verifyDependencyPath 比较打开时的文件身份和当前路径所指的对象，
// 发现替换时通知调用方重新扫描。
func verifyDependencyPath(file *os.File, opened os.FileInfo) error {
	current, err := os.Stat(file.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(opened, current) {
		return fmt.Errorf("%w: dependency path %s was replaced", errChanged, file.Name())
	}
	return nil
}

// dependencyError 文件消失可能由并发编辑造成，按输入变化重试。权限等其他错误保留原始原因。
func dependencyError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: dependency path %s disappeared (%v)", errChanged, path, err)
	}
	return err
}

// verifyDepfilePath 检查依赖文件能否无歧义地表示给定路径，无法往返还原的名称不得参与缓存。
func verifyDepfilePath(path string) error {
	// POSIX 文件名可以包含反斜杠，Clang 写入依赖文件时可能将它解释成目录分隔符，
	// 指向另一个文件。
	if runtime.GOOS != "windows" && strings.ContainsRune(path, '\\') {
		return fmt.Errorf("%w: compiler dependency paths cannot represent a literal backslash in %q", errUntracked, path)
	}
	return nil
}

// filesMatch 重新绑定并读取已有依赖，分别验证文件摘要和可选的工程管理文件查找记录。
// 即使复用当前动作的预处理证明，仍须逐个检查实际文件。
func filesMatch(a Action, prior []fileInput) bool {
	if len(prior) == 0 {
		return true
	}
	trackedNames := prior[len(prior)-1].Kind == "lookup"
	if trackedNames {
		last := prior[len(prior)-1]
		if last.Path != "@workspace-metadata" || a.inputState == nil || last.Digest != a.inputState.managementNames || len(prior) == 1 {
			return false
		}
		prior = prior[:len(prior)-1]
	}
	var reads []dependencyRead
	reuseProof := a.inputState != nil && slices.Equal(a.inputState.proven, prior)
	if !reuseProof {
		reads = make([]dependencyRead, 0, len(prior))
	}
	for _, file := range prior {
		var binding dependencyPath
		if a.inputState != nil {
			binding = a.inputState.bound[file.Path]
		}
		if binding.physical == "" {
			path, ok := a.physicalPath(file.Path)
			if !ok {
				return false
			}
			binding = bindDependency(a, path, file.Path)
		}
		current, data, err := dependency(a, binding)
		if err != nil || current != file {
			return false
		}
		if !reuseProof {
			reads = append(reads, dependencyRead{path: binding, data: data})
		}
	}
	return verifyDependencySpellings(a, prior, reads) == nil &&
		(a.inputState == nil || !a.inputState.managementLookup || trackedNames)
}

// parseDepfile 按 GCC 和 Clang 的单目标 Make 依赖语法解析路径。先合并续行，
// 再区分目标分隔符、转义冒号和 Windows 盘符，遇到额外规则时拒绝猜测。
func parseDepfile(data string) ([]string, error) {
	data = strings.NewReplacer("\\\r\n", " ", "\\\n", " ").Replace(data)
	start := -1
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\\':
			if i+1 < len(data) && (data[i+1] == ':' || data[i+1] == '\\') {
				i++
			}
		case ':':
			if i+1 < len(data) && (data[i+1] == '\\' || data[i+1] == '/') {
				continue
			}
			start = i + 1
		}
		if start >= 0 {
			break
		}
	}
	if start < 0 {
		return nil, errDepfile
	}
	var paths []string
	var word strings.Builder
	flush := func() {
		if word.Len() != 0 {
			paths = append(paths, word.String())
			word.Reset()
		}
	}
	for i := start; i < len(data); i++ {
		ch := data[i]
		switch ch {
		case ' ', '\t':
			flush()
		case '\r', '\n':
			flush()
			if strings.TrimSpace(data[i:]) != "" {
				return nil, errDepfile
			}
			i = len(data)
		case '\\':
			if i+1 < len(data) && strings.ContainsRune(" \t#:\\", rune(data[i+1])) {
				// UNC 路径开头的双反斜杠属于路径本身，不能像普通转义那样合并成一个。
				if word.Len() == 0 && data[i+1] == '\\' {
					word.WriteByte(ch)
				}
				i++
				ch = data[i]
			}
			word.WriteByte(ch)
		case '$':
			if i+1 < len(data) && data[i+1] == '$' {
				i++
			}
			word.WriteByte(ch)
		case '#', 0:
			return nil, errDepfile
		default:
			word.WriteByte(ch)
		}
	}
	flush()
	if len(paths) == 0 {
		return nil, errDepfile
	}
	return paths, nil
}

// RebaseDepfile 将工具看到的路径逐项还原为动作缓存使用的拼写，
// 然后按 Make 语法重新转义特殊字符并写成一条目标规则。
func RebaseDepfile(data, target string, restore func(string) (string, error)) (string, error) {
	paths, err := parseDepfile(data)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(target)
	out.WriteByte(':')
	escape := strings.NewReplacer("$", "$$", " ", "\\ ", "\t", "\\\t", "#", "\\#")
	for _, path := range paths {
		path, err = restore(path)
		if err != nil {
			return "", err
		}
		out.WriteByte(' ')
		out.WriteString(escape.Replace(filepath.ToSlash(path)))
	}
	out.WriteByte('\n')
	return out.String(), nil
}
