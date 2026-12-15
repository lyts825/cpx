package toolchain

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"cpx/internal/platform"
)

// Candidate describes a complete driver pair. Discovery inspects paths only.
// Compiler arguments are always supplied by cpx, never by a project or PATH.
type Candidate struct {
	ID     string `json:"id"`
	Family string `json:"family"`
	Target string `json:"target"`
	CC     string `json:"cc"`
	CXX    string `json:"cxx"`
	AR     string `json:"ar"`
	Linker string `json:"linker"`
}

func nativeFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 &&
		(runtime.GOOS == "windows" || info.Mode()&0111 != 0)
}

func (c Candidate) paths() []string { return []string{c.CC, c.CXX, c.AR, c.Linker} }

func (c Candidate) identity(project, realProject string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s", c.Family, c.Target)
	for _, p := range c.paths() {
		if !filepath.IsAbs(p) || !nativeFile(p) {
			return "", fmt.Errorf("编译工具缺失或不可执行 %q", p)
		}
		real, err := platform.CanonicalPath(p)
		if err != nil {
			return "", err
		}
		if compilerInside(project, p) || compilerInside(realProject, real) {
			return "", fmt.Errorf("不能使用工程目录中的编译工具 %q", p)
		}
		if runtime.GOOS == "windows" {
			real = strings.ToLower(real)
		}
		fmt.Fprintf(h, "\x00%s", real)
	}
	return fmt.Sprintf("%s-%x", c.Family, h.Sum(nil)[:8]), nil
}

func compilerInside(project, path string) bool {
	if project == "" || filepath.Dir(project) == project {
		return false
	}
	rel, err := filepath.Rel(project, path)
	return err == nil && filepath.IsLocal(rel)
}

func sameToolName(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// CC and CXX may be names or absolute paths. Use them as preferences among
// recognized installations only. In particular, never split a shell command.
func compilerPreference(c Candidate, cc, cxx string) int {
	matches := func(path, hint string) bool {
		if hint == "" {
			return false
		}
		if filepath.IsAbs(hint) {
			return sameToolName(path, filepath.Clean(hint))
		}
		name := filepath.Base(path)
		return sameToolName(name, hint) || runtime.GOOS == "windows" && sameToolName(name, hint+".exe")
	}
	score := 0
	if matches(c.CC, cc) {
		score++
	}
	if matches(c.CXX, cxx) {
		score++
	}
	return score
}

// Discover searches installations in a stable order, without recursively
// walking user directories or executing a compiler to identify it.
func Discover(ctx context.Context, project string) ([]Candidate, error) {
	return discover(ctx, project, "")
}

func DiscoverAt(ctx context.Context, project, path string) ([]Candidate, error) {
	return discover(ctx, project, path)
}

func discover(ctx context.Context, project, path string) ([]Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject := ""
	if project != "" {
		var err error
		realProject, err = platform.CanonicalPath(project)
		if err != nil {
			return nil, err
		}
	}
	cc, cxx := os.Getenv("CC"), os.Getenv("CXX")
	var dirs []string
	for _, file := range []string{cc, cxx} {
		if filepath.IsAbs(file) && !strings.HasPrefix(file, "\\\\") {
			dirs = append(dirs, filepath.Dir(file))
		}
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, localToolDirs()...)
	if path != "" {
		dirs = []string{filepath.Dir(path)}
	}
	var result []Candidate
	seen := map[string]bool{}
	add := func(c Candidate) {
		if path != "" && !sameToolName(c.CC, path) && !sameToolName(c.CXX, path) {
			return
		}
		id, err := c.identity(project, realProject)
		if err != nil {
			return
		}
		c.ID = id
		result = append(result, c)
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(dir) || strings.HasPrefix(dir, "\\\\") {
			continue
		}
		dir = filepath.Clean(dir)
		key := dir
		if runtime.GOOS == "windows" {
			key = strings.ToLower(dir)
		}
		if seen[key] || compilerInside(project, dir) {
			continue
		}
		seen[key] = true
		for _, candidate := range compilerPairs(dir) {
			add(candidate)
		}
	}
	if runtime.GOOS == "windows" {
		for _, candidate := range studioCandidates(ctx) {
			add(candidate)
		}
	}
	if cc != "" || cxx != "" {
		slices.SortStableFunc(result, func(a, b Candidate) int {
			return compilerPreference(b, cc, cxx) - compilerPreference(a, cc, cxx)
		})
	}
	// Keep the preferred spelling of a symlinked or versioned driver.
	result = slices.DeleteFunc(result, func(c Candidate) bool {
		duplicate := seen[c.ID]
		seen[c.ID] = true
		return duplicate
	})
	return result, ctx.Err()
}

// Accept versioned pairs as well as distribution-prefixed executables.
// The suffix is shared by CC and CXX so separate installations never mix.
var compilerName = regexp.MustCompile(`^((?:x86_64-(?:w64-mingw32|linux-gnu)-)?)(gcc|clang)(-[0-9]+(?:\.[0-9]+)*)?$`)

func compilerPairs(dir string) []Candidate {
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
		// Only stage a dedicated MinGW prefix, never a general PATH directory.
		if !strings.EqualFold(filepath.Base(dir), "bin") {
			return nil
		}
		prefix := filepath.Dir(dir)
		if filepath.Dir(prefix) == prefix {
			return nil
		}
		if !hasMinGWHeaders(prefix) {
			if c, ok := standaloneLLVM(dir); ok {
				return []Candidate{c}
			}
			return nil
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := []string{"gcc", "clang"}
	for _, entry := range entries {
		name := entry.Name()
		if runtime.GOOS == "windows" {
			name = strings.ToLower(name)
		}
		if strings.HasSuffix(name, suffix) {
			name = strings.TrimSuffix(name, suffix)
			if name != "gcc" && name != "clang" && compilerName.MatchString(name) {
				names = append(names, name)
			}
		}
	}
	var found []Candidate
	for _, name := range names {
		match := compilerName.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		prefix, family, version := match[1], match[2], match[3]
		if prefix != "" && (runtime.GOOS == "windows") != strings.Contains(prefix, "mingw") {
			continue
		}
		cxx := "g++"
		if family == "clang" {
			cxx = "clang++"
		}
		c := Candidate{Family: family, Target: HostTarget(), CC: filepath.Join(dir, name+suffix), CXX: filepath.Join(dir, prefix+cxx+version+suffix)}
		if !nativeFile(c.CC) || !nativeFile(c.CXX) {
			continue
		}
		find := func(options ...string) string {
			for _, base := range []string{dir, "/usr/bin", "/bin"} {
				if base != dir && runtime.GOOS == "windows" {
					break
				}
				for _, option := range options {
					path := filepath.Join(base, option+suffix)
					if nativeFile(path) {
						return path
					}
				}
			}
			return ""
		}
		if family == "clang" {
			c.AR = find("llvm-ar"+version, "llvm-ar", prefix+"ar", "ar")
			c.Linker = find("ld.lld"+version, "ld.lld", prefix+"ld", "ld")
		} else {
			c.AR = find(prefix+"ar", "ar", prefix+"gcc-ar"+version, "gcc-ar")
			c.Linker = find(prefix+"ld", "ld")
		}
		if c.AR != "" && c.Linker != "" {
			found = append(found, c)
		}
	}
	return found
}

// Windows installations of LLVM can use a separately installed Visual C++
// toolset and SDK. They still need an archiver and the COFF linker.
func standaloneLLVM(bin string) (Candidate, bool) {
	c := Candidate{Family: "clang-msvc", Target: platform.MSVCTarget,
		CC: filepath.Join(bin, "clang.exe"), CXX: filepath.Join(bin, "clang.exe"),
		AR: filepath.Join(bin, "llvm-ar.exe"), Linker: filepath.Join(bin, "lld-link.exe")}
	return c, nativeFile(c.CC) && nativeFile(c.AR) && nativeFile(c.Linker)
}

func hasMinGWHeaders(prefix string) bool {
	for _, rel := range []string{"include/_mingw.h", "x86_64-w64-mingw32/include/_mingw.h", "x86_64-w64-windows-gnu/include/_mingw.h"} {
		if info, err := os.Stat(filepath.Join(prefix, rel)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// OpenLocal rechecks paths on every invocation. A binding cannot inject
// command arguments or change the executable by reordering PATH.
func OpenLocal(ctx context.Context, cache, project string, c Candidate) (*Tools, error) {
	return OpenLocalSnapshot(ctx, cache, project, c, false)
}

// OpenLocalSnapshot can regenerate the private MSVC copy, without modifying the host.
func OpenLocalSnapshot(ctx context.Context, cache, project string, c Candidate, repair bool) (*Tools, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject, err := platform.CanonicalPath(project)
	if err != nil {
		return nil, err
	}
	id, err := c.identity(project, realProject)
	if err != nil {
		return nil, err
	}
	if id != c.ID {
		return nil, fmt.Errorf("编译器路径已变化 %s", c.ID)
	}
	if c.Target == platform.MSVCTarget {
		t, err := openStudio(ctx, cache, c, repair)
		if err != nil {
			return nil, err
		}
		t.Local = &c
		return t, nil
	}
	if c.Target != HostTarget() || !slices.ContainsFunc(compilerPairs(filepath.Dir(c.CC)), func(item Candidate) bool {
		item.ID = id
		return c == item
	}) {
		return nil, fmt.Errorf("本机编译器组合已变化 %s", c.CC)
	}
	h := sha256.New()
	fmt.Fprintf(h, "cpx-local-v1\x00%s", id)
	for _, p := range c.paths() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sum := sha256.New()
		_, err = io.Copy(sum, file)
		file.Close()
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(h, "\x00%s\x00%x", p, sum.Sum(nil))
	}
	t := &Tools{Local: &c, Root: filepath.Dir(c.CC), ID: fmt.Sprintf("%x", h.Sum(nil)), Target: c.Target, CompilerTarget: c.Target,
		Flavor: c.Family, CC: c.CC, CXX: c.CXX, AR: c.AR, Linker: c.Linker}
	if runtime.GOOS == "windows" {
		t.Root = filepath.Dir(t.Root)
		if c.Family == "clang" {
			t.CCArgs = []string{"--target=" + platform.WindowsTarget, "--sysroot=" + t.Root, "-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"}
			t.CXXArgs = slices.Clone(t.CCArgs)
		}
	}
	return t, nil
}
