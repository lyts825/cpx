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

var errUntracked = errors.New("input discovery cannot be verified")

type treeEntry struct {
	Name     string
	Type     string
	Link     string
	Resolved string
}

type treeState struct {
	Management string
	Digest     string
	Resolved   string
	Links      []treeLink
	Err        error
}

type treeLink struct {
	Path   string
	Target string
}

type treeRead struct {
	done  chan struct{}
	state treeState
}

type rootSnapshot struct {
	latest  *treeRead
	pending *treeRead
	reading bool
}

// SearchSnapshot shares directory name lists within one build. Rechecks can
// share a read that begins after each caller reaches its verification boundary.
type SearchSnapshot struct {
	headers      *HeaderCache
	mu           sync.Mutex
	trees        map[string]*rootSnapshot
	preprocessor sync.Map
	ppOnce       sync.Once
	ppSlots      chan struct{}
	traversals   sync.Map
}

// inputValidation is local to one prepared action, including its retries.
type inputValidation struct {
	managementNames  string
	managementLookup bool
	bound            map[string]dependencyPath
	proven           []fileInput
	traversals       []localTraversal
	excluded         []string
	dirs             map[string]headerDirectory
}

type dependencyPath struct {
	physical     string
	logical      string
	immutableKey string
}

type dependencyRead struct {
	path dependencyPath
	data []byte
}

func NewSearchSnapshot() *SearchSnapshot {
	return &SearchSnapshot{}
}

func actionPath(workspace, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	return filepath.Clean(path)
}

func pathID(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func under(root, path string) bool {
	// The action prepares absolute, cleaned native paths. Avoid repeatedly
	// folding whole Windows names or constructing a relative path just to
	// classify files and directory entries. Non-ASCII folds can change byte
	// length, so use filepath.Rel when that rare comparison is ambiguous.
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

func nonASCII(r rune) bool { return r > 127 }

func immutable(a Action, path string) bool {
	for _, root := range a.ImmutableRoots {
		if under(root.Path, path) {
			return true
		}
	}
	return false
}

func reserved(a Action, path string) bool {
	for _, excluded := range excludedPaths(a) {
		if under(excluded, path) {
			return true
		}
	}
	return false
}

func excludedPaths(a Action) []string {
	if a.inputState != nil && a.inputState.excluded != nil {
		return a.inputState.excluded
	}
	paths := []string{filepath.Join(a.Workspace, ".git"), filepath.Join(a.Workspace, ".cpx")}
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) && under(a.Workspace, a.CacheDir) {
		paths = append(paths, a.CacheDir)
	}
	if a.inputState != nil {
		a.inputState.excluded = paths
	}
	return paths
}

func mutable(a Action, path string) bool {
	for _, root := range a.SearchRoots {
		if under(root, path) && (!reserved(a, path) || reserved(a, root)) {
			return true
		}
	}
	return false
}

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
			if management != "" {
				names = append(names, rootInput{Path: a.logicalPath(root), Digest: management})
			}
			base.SearchRoots = append(base.SearchRoots, rootInput{Path: a.logicalPath(root), Digest: digest})
		}
		a.inputState.managementNames = fingerprint("workspace-metadata/v1", names)
	}
	return base, nil
}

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

		// Requests registered during this read may have reached their boundary
		// after a directory was enumerated. They wait for the next batch.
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

// These ordinary workspace files are not usually compiler inputs. Keep a
// separate name digest so a macro, include or existence query can opt its
// translation unit back into tracking them, even when a file is absent.
func managementFile(name string) bool {
	switch strings.ToLower(name) {
	case "cpx.lock", "cpx.toml", "cpx-toolchain.toml", ".gitignore", ".gitattributes", ".editorconfig", "readme.md", "changelog.md", "project_status.md", "design.md", "agents.md":
		return true
	}
	return false
}

func (a Action) noteManagementLookup(name string) {
	if a.inputState != nil && !a.inputState.managementLookup &&
		(managementFile(filepath.Base(name)) || runtime.GOOS == "windows" && strings.Contains(name, "~")) {
		a.inputState.managementLookup = true
	}
}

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
	// WalkDir does not follow a link at the search root. Require the target
	// namespace to be independently searched, or covered by an immutable tree.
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

var errDepfile = errors.New("dependency file is unavailable or unsupported")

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
			// Probe sources and search directories use absolute paths. Clang
			// emits a relative name for an unresolved lookup with -MG.
			// Search directory snapshots authenticate its absence.
			a.noteManagementLookup(path)
			continue
		}
		path = actionPath(a.Directory, path)
		if seen[pathID(path)] {
			continue
		}
		seen[pathID(path)] = true
		// Some Clang versions report the imported PCM in the depfile.
		// Its digest is already keyed by the explicit action input.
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
	// A file may be replaced while its handle is open. In addition to the
	// bytes read from the handle, recheck that the name still denotes it.
	if err := verifyDependencyPath(file, stat); err != nil {
		return result, nil, dependencyError(path, err)
	}
	result.Digest = bytesDigest(data)
	return result, data, nil
}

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

func dependencyError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: dependency path %s disappeared (%v)", errChanged, path, err)
	}
	return err
}

func verifyDepfilePath(path string) error {
	// Clang normalizes a literal POSIX backslash to a separator in depfiles.
	// A depfile could then identify a different, existing input.
	if runtime.GOOS != "windows" && strings.ContainsRune(path, '\\') {
		return fmt.Errorf("%w: compiler dependency paths cannot represent a literal backslash in %q", errUntracked, path)
	}
	return nil
}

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

// parseDepfile reads GCC/Clang make syntax with a single -MT target. It accepts
// native Windows separators and drive colons while decoding make escaping.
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
				// A native UNC path starts with two backslashes.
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

// RebaseDepfile restores the paths in a native compiler's single-target make
// dependency file to the spellings used by the action cache.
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
