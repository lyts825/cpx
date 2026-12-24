// new.go 负责工程模板与单文件脚本的校验、内存生成以及带租约保护和失败回滚的落盘初始化，
// 服务于 `kaede new` 与 `kaede init` 命令。
//
// new.go validates, renders in memory, and atomically initializes project templates and single-file scripts
// under directory leases with rollback on failure, backing `kaede new` and `kaede init`.

package cli

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// projectName 限制新建工程的目录名，使其可直接用作初始包名。平台保留名另由模型层检查。
// projectName constrains directory names for newly created projects so they are valid initial package names;
// platform-reserved names are checked separately in internal/model.
var projectName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

// templateFile 将相对路径和待写入文本配对，先在内存中准备模板，再由初始化流程统一创建。
// templateFile pairs a relative output path with its rendered content before creation on disk.
type templateFile struct {
	// name 为相对于目标包目录或工程根目录的输出路径，body 为待写入文件的模板文本内容。
	// name is the output path relative to the package or project root; body is the rendered template content.
	name, body string
}

// projectTemplate 汇总产物类型、语言标准、工作区和可移植目标选择，
// 供清单与源文件模板共同使用。
// projectTemplate aggregates target kind, language standard, workspace layout, and portable/thread options
// shared by manifest and source template generators.
type projectTemplate struct {
	kind      string // 目标类型：bin、staticlib、sharedlib 或 header-only。 / Target kind: bin, staticlib, sharedlib, or header-only.
	edition   string // 语言标准（C++ 如 c++20，C 如 c17）。 / Language standard (e.g., c++20 for C++, c17 for C).
	useC      bool   // true 表示生成 C 模板，false 表示生成 C++ 模板。 / True for C templates, false for C++.
	workspace bool   // true 表示生成包含 app/lib 成员目录的工作区模板。 / True to generate a workspace with an app/lib member directory.
	script    bool   // true 表示生成带 // /// cpx 内联元数据的单文件脚本。 / True to generate a single-file script with inline // /// cpx metadata.
	portable  bool   // true 表示使用格式 2 并配置原生与 WASI 可移植矩阵。 / True to emit schema v2 with native + WASI portable targets.
	threads   bool   // true 表示生成多线程示例并切换为 wasm32-wasip1-threads 目标（自动启用 portable）。 / True to emit threaded examples targeting wasm32-wasip1-threads (implies portable).
}

// newProjectTemplate 在创建任何文件前检查模板组合。脚本可根据指定文件扩展名推断语言，
// 线程模板同时启用可移植工程配置。
// newProjectTemplate validates template option combinations before writing any files.
// Script mode infers the language from the file extension, and --threads automatically enables --portable.
func newProjectTemplate(o options) (projectTemplate, error) {
	t := projectTemplate{
		kind:      "bin",
		useC:      o.values["c"] != "",
		workspace: o.values["workspace"] != "",
		script:    o.values["script"] != "",
		portable:  o.values["portable"] != "" || o.values["threads"] != "",
		threads:   o.values["threads"] != "",
	}
	if t.script && len(o.positional) == 1 {
		if t.useC && !scriptUsesC(o.positional[0]) {
			return t, usageError("--c 脚本需要 .c 扩展名")
		}
		t.useC = scriptUsesC(o.positional[0])
	}
	shared, headerOnly, lib := o.values["shared"] != "", o.values["header-only"] != "", o.values["lib"] != ""
	if t.portable && (t.script || shared) {
		return t, usageError("--portable 和 --threads 需要工程清单和静态链接，不能与 --script 或 --shared 同用")
	}
	if t.script && (shared || headerOnly || lib || t.workspace) {
		return t, usageError("--script 不能与 --lib、--shared、--header-only 或 --workspace 一起使用")
	}
	switch {
	case shared && headerOnly:
		return t, usageError("--shared 和 --header-only 只能选择一个")
	case shared:
		t.kind = "sharedlib"
	case headerOnly:
		t.kind = "header-only"
	case lib:
		t.kind = "staticlib"
	}
	if t.useC {
		t.edition = cmp.Or(o.values["edition"], "c17")
		if !slices.Contains([]string{"c89", "c90", "c99", "c11", "c17", "c23"}, t.edition) {
			return t, usageError("--c 不支持 --edition %q；可选 c89、c90、c99、c11、c17、c23", t.edition)
		}
	} else {
		t.edition = cmp.Or(o.values["edition"], "c++20")
		if model.CXXLevel(t.edition) == 0 {
			return t, usageError("--edition %q 不是受支持的 C++ 标准；C 标准需要 --c", t.edition)
		}
	}
	return t, nil
}

// templateResolveTargets 为普通模板预置 Windows 和 Linux 两个原生解析目标。
// templateResolveTargets seeds standard templates with Windows and Linux native resolve targets.
const templateResolveTargets = `resolve-targets = [
  { target = "x86_64-w64-windows-gnu" },
  { target = "x86_64-unknown-linux-gnu" },
]
`

// portableWorkspace 为可移植模板增加两个宿主下的 WASI 目标，
// 并通过环境继承复用默认、持续集成和可移植配置。
// portableWorkspace adds WASI resolve targets for both hosts and defines inherited default, ci, and portable environments.
const portableWorkspace = `resolve-targets = [
  { target = "x86_64-w64-windows-gnu" },
  { target = "x86_64-unknown-linux-gnu" },
  { host = "x86_64-w64-windows-gnu", target = "wasm32-wasip1" },
  { host = "x86_64-unknown-linux-gnu", target = "wasm32-wasip1" },
]

[environments.default]
profile = "debug"
layout = "isolated"

[environments.ci]
extends = "default"
profile = "release"

[environments.portable]
extends = "ci"
target = "wasm32-wasip1"
prebuilt = "never"
`

// workspaceHeader 根据模板选择清单格式和解析矩阵。独立工作区额外登记成员，
// 线程模板会同时替换矩阵和环境里的 WASI 目标。
// workspaceHeader formats the manifest version, optional member list, and resolve matrix;
// threaded templates swap WASI targets in both the matrix and environments.
func (t projectTemplate) workspaceHeader(member string) string {
	version, targets := 1, templateResolveTargets
	if t.portable {
		version, targets = 2, portableWorkspace
		if t.threads {
			targets = strings.ReplaceAll(targets, model.WASITarget, model.WASIThreadsTarget)
		}
	}
	var members string
	if member != "" {
		members = fmt.Sprintf("members = [%q]\n", member)
	}
	return fmt.Sprintf("format = %d\n\n[workspace]\n%s%s", version, members, targets)
}

// threadedCMain 为 C 语言线程示例生成包含创建、等待和结果检查的完整入口，
// 使线程支持可通过运行示例验证。
// threadedCMain provides the pthread-based C entry point that creates, joins, and verifies a worker thread.
const threadedCMain = `#include "greeting.h"
#include <pthread.h>
#include <stdio.h>

static void *add(void *arg) {
    int *value = (int *)arg;
    *value += 22;
    return NULL;
}

int main(void) {
    int answer = 20;
    pthread_t worker;
    if (pthread_create(&worker, NULL, add, &answer) != 0) {
        fputs("pthread_create failed\n", stderr);
        return 1;
    }
    if (pthread_join(worker, NULL) != 0) {
        fputs("pthread_join failed\n", stderr);
        return 1;
    }
    printf("%s answer=%d\n", greeting(), answer);
    return answer == 42 ? 0 : 1;
}
`

// files 在内存中生成包清单、示例代码和冒烟测试。
// 源文件扩展名、接口声明与测试依赖必须对应用户所选的语言标准和目标类型。
// files renders the package manifest, sample sources, and smoke test in memory,
// keeping file extensions, signatures, and test dependencies aligned with the chosen language and target kind.
func (t projectTemplate) files(name string) (string, []templateFile) {
	var manifest strings.Builder
	if t.workspace {
		manifest.WriteString("format = 1\n")
	} else {
		manifest.WriteString(t.workspaceHeader(""))
	}
	fmt.Fprintf(&manifest, `
[package]
name = %q
version = "0.1.0"
`, name)
	if !t.useC {
		fmt.Fprintf(&manifest, "edition = %q\n", t.edition)
	}
	manifest.WriteString("\n[dependencies]\n")
	fmt.Fprintf(&manifest, "\n[[targets]]\nname = %q\nkind = %q\n", name, t.kind)

	header, signature, empty, extension := "#pragma once\n", "const char *greeting()", "greeting()[0] == '\\0'", "cpp"
	implementationPrefix := "inline "
	main := `#include "greeting.hpp"
#include <iostream>

int main() {
    std::cout << greeting() << '\n';
}
`
	if t.useC {
		signature, extension = "const char *greeting(void)", "c"
		implementationPrefix = "static inline "
		// 早期 C 标准没有 inline 关键字，头文件中的实现改用内部链接，避免不同翻译单元间重复定义。
		// Earlier C standards lack the inline keyword, so use internal linkage in headers to avoid duplicate symbols.
		if t.edition == "c89" || t.edition == "c90" {
			implementationPrefix = "static "
		}
		main = `#include "greeting.h"
#include <stdio.h>

int main(void) {
    return puts(greeting()) < 0;
}
`
	} else if t.kind != "sharedlib" && model.CXXLevel(t.edition) >= 2017 {
		// C++17 及以上非共享库模板改用 inline constexpr std::string_view；共享库保持 const char * 以简化跨模块 ABI。
		// Use inline constexpr std::string_view for C++17+ non-shared templates; shared libraries keep const char * for a simpler ABI.
		header += "#include <string_view>\n"
		signature, empty = "std::string_view greeting() noexcept", "greeting().empty()"
		implementationPrefix = "inline constexpr "
	}
	threadedC := t.threads && t.kind == "bin" && t.useC
	threadedCXX := t.threads && !t.useC && model.CXXLevel(t.edition) >= 2011
	if threadedC {
		main = threadedCMain
	} else if threadedCXX && t.kind == "bin" {
		main = `#include "greeting.hpp"
#include <atomic>
#include <iostream>
#include <thread>

int main() {
    std::atomic<int> answer{0};
    std::thread first([&] { answer.fetch_add(20); });
    std::thread second([&] { answer.fetch_add(22); });
    first.join();
    second.join();
    std::cout << greeting() << " answer=" << answer.load() << '\n';
    return answer.load() == 42 ? 0 : 1;
}
`
	}
	headerName := "greeting.hpp"
	if t.useC {
		headerName = "greeting.h"
	}
	header += "\n"
	include := fmt.Sprintf("#include %q\n\n", headerName)
	greeting := fmt.Sprintf("%s {\n    return \"Hello from %s!\";\n}\n", signature, name)
	var files []templateFile
	switch t.kind {
	case "bin", "header-only":
		header += implementationPrefix + greeting
		if t.kind == "bin" {
			files = append(files, templateFile{"src/main." + extension, main})
		}
	case "staticlib", "sharedlib":
		// 共享库模板在构建库本身时定义导出宏，使用方包含同一头文件时走导入声明分支。
		// Shared library templates export symbols while building the library and import them when included by consumers.
		if t.kind == "sharedlib" {
			header += `#if defined(_WIN32) && defined(CPX_BUILD_GREETING)
#  define CPX_GREETING_API __declspec(dllexport)
#elif defined(_WIN32)
#  define CPX_GREETING_API __declspec(dllimport)
#else
#  define CPX_GREETING_API
#endif

` + "CPX_GREETING_API " + signature + ";\n\n#undef CPX_GREETING_API\n"
			manifest.WriteString("defines = [\"CPX_BUILD_GREETING\"]\n")
		} else {
			header += signature + ";\n"
		}
		files = append(files, templateFile{"src/greeting." + extension, include + greeting})
	}
	if len(files) != 0 {
		fmt.Fprintf(&manifest, "sources = [%q]\n", "src/**/*."+extension)
	}
	manifest.WriteString("public-headers = [\"include\"]\n")
	if t.useC {
		fmt.Fprintf(&manifest, "c-standard = %q\n", t.edition)
	}

	if threadedC {
		// Windows GNU 目标链接 pthread 接口需要显式声明 winpthread 系统库。
		// On Windows GNU targets, pthread calls require linking winpthread explicitly.
		fmt.Fprintf(&manifest, `
[[targets.platform]]
when = { target = %q }
system-libraries = ["winpthread"]
`, platform.WindowsTarget)
	}

	testSource := "tests/smoke." + extension
	fmt.Fprintf(&manifest, `
[[targets]]
name = %q
kind = "test"
sources = [%q]
public-headers = ["include"]
`, name+"-test", "tests/**/*."+extension)
	if t.useC {
		fmt.Fprintf(&manifest, "c-standard = %q\n", t.edition)
	}
	// 库模板的测试直接依赖库目标。可执行模板的示例接口放在头文件中，测试无需再链接程序入口。
	// Library template tests depend on the library target; bin templates keep greeting() in a header so tests skip main().
	if t.kind != "bin" {
		fmt.Fprintf(&manifest, "dependencies = [%q]\n", name)
	}
	mainSignature := "int main()"
	if t.useC {
		mainSignature = "int main(void)"
	}
	smoke := fmt.Sprintf("%s%s {\n    return %s ? 1 : 0;\n}\n", include, mainSignature, empty)
	if threadedCXX {
		smoke = fmt.Sprintf(`#include "greeting.hpp"
#include <thread>

int main() {
    bool empty = true;
    std::thread worker([&] { empty = %s; });
    worker.join();
    return empty ? 1 : 0;
}
`, empty)
	}
	return manifest.String(), append(files, templateFile{"include/" + headerName, header}, templateFile{testSource, smoke})
}

// createScriptFile 在目录租约内初始化脚本。新文件写入完整示例，
// 已有源文件仅在缺少元数据时添加声明，并保留原有权限。
// createScriptFile initializes a single-file script under a directory lease. New files receive a full example;
// existing source files only get inline metadata prepended when missing, preserving file permissions.
func createScriptFile(path string, template projectTemplate) (_ string, resultErr error) {
	if path == "" {
		if template.useC {
			path = "main.c"
		} else {
			path = "main.cpp"
		}
	}
	dest, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if !isScriptPath(dest) {
		return "", usageError("脚本文件 %q 需要 C/C++ 源文件扩展名（如 .cpp 或 .c）", path)
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if canonical, err := scriptEditPath(dest); err == nil {
		// 已有文件先解析真实路径再加目录锁，避免符号链接绕过并发互斥。
		// Canonicalize existing files before taking the directory lease so symlinks cannot bypass concurrency locking.
		dest = canonical
		dir = filepath.Dir(dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	release, acquired, err := platform.TryDirectoryLease(dir)
	if err != nil {
		return "", err
	}
	if !acquired {
		return "", fmt.Errorf("WORKSPACE_BUSY: 脚本目录正在被另一个 cpx 进程修改")
	}
	defer releaseAfter(&resultErr, release)
	if info, err := os.Stat(dest); err == nil {
		if !info.Mode().IsRegular() {
			return "", usageError("脚本路径 %q 应指向普通源文件", path)
		}
		data, err := os.ReadFile(dest)
		if err != nil {
			return "", err
		}
		meta, span, err := parseScriptMetadata(data)
		// 已有内联元数据块时保持幂等，不覆盖用户编辑过的内容。
		// Stay idempotent when an inline metadata block already exists so user edits are never overwritten.
		if err != nil || span.found {
			return dest, err
		}
		meta.Edition, meta.ListStyleDeps = template.edition, true
		updated, err := updateScriptMetadata(data, span, meta)
		if err != nil {
			return "", err
		}
		return dest, writeFileIfChanged(dest, updated, info.Mode().Perm())
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var body string
	if template.useC {
		body = fmt.Sprintf(`// /// cpx
// edition = %q
// dependencies = []
// ///

#include <stdio.h>

int main(void) {
    puts("Hello from Kaede script!");
    return 0;
}
`, template.edition)
	} else {
		body = fmt.Sprintf(`// /// cpx
// edition = %q
// dependencies = []
// ///

#include <iostream>

int main() {
    std::cout << "Hello from Kaede script!\n";
}
`, template.edition)
	}
	if _, err := platform.CreateFile(dest, templateBytes(body), 0o644); err != nil {
		return "", fmt.Errorf("无法创建脚本 %s: %w", dest, err)
	}
	return dest, nil
}

// createProject 按用户提供的目录名称校验包名，并允许创建缺失的工程目录。
// createProject validates the directory basename as a package name and creates missing directories as needed.
func createProject(path string, template projectTemplate) (string, string, error) {
	return writeProjectTemplate(path, template, true)
}

// initProject 在已有目录中初始化工程，目录名不能直接作为包名时生成有效的替代名称。
// initProject initializes a project in an existing directory, deriving a valid fallback package name when necessary.
func initProject(path string, template projectTemplate) (string, string, error) {
	return writeProjectTemplate(path, template, false)
}

// writeProjectTemplate 持有根目录和成员目录的租约后创建模板文件，最后发布根清单。
// 失败时按相反顺序移除本次创建且尚未提交的内容。
// writeProjectTemplate acquires leases on root and member directories, writes template files, and publishes
// the root manifest last, rolling back uncommitted paths in reverse order if an error occurs.
func writeProjectTemplate(path string, template projectTemplate, createDirectory bool) (_ string, _ string, resultErr error) {
	dest, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	name := filepath.Base(dest)
	if createDirectory && (!projectName.MatchString(name) || !model.ValidName(name)) {
		return "", "", usageError("工程目录名 %q 必须以字母开头，仅使用字母、数字、- 或 _，并避开系统保留名称", name)
	}
	if !createDirectory {
		name = initPackageName(name)
	}
	manifest, files := template.files(name)
	directories := []string{dest}
	packageDir := dest
	// 工作区模板将包清单放在成员目录，根清单只声明工作区和成员，避免把同一包登记两次。
	// Workspace templates place the package manifest inside the member directory so the root manifest only lists workspace members.
	if template.workspace {
		member := "app"
		if template.kind != "bin" {
			member = "lib"
		}
		packageDir = filepath.Join(dest, member)
		directories = append(directories, packageDir)
		files = append(files, templateFile{"kaede.toml", manifest})
		manifest = template.workspaceHeader(member)
	}
	files = append(files, templateFile{".gitignore", ".kaede/\n"})

	var created []string
	var releases []func() error
	var committed bool
	// 仅在未提交根清单且中途失败时按逆序回滚本次创建的条目；锁租约始终按获取逆序释放。
	// Roll back created paths in reverse order only on failure before the root manifest is committed; always release leases in LIFO order.
	defer func() {
		if resultErr != nil && !committed {
			for i := len(created) - 1; i >= 0; i-- {
				if err := platform.Remove(created[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
		for i := len(releases) - 1; i >= 0; i-- {
			resultErr = errors.Join(resultErr, releases[i]())
		}
	}()

	for _, dir := range directories {
		if createDirectory || dir != dest {
			if err := ensureProjectDirectory(dir, &created); err != nil {
				return "", "", err
			}
		} else if exists, err := platform.DirectoryExists(dir); err != nil {
			return "", "", err
		} else if !exists {
			return "", "", fmt.Errorf("工程目录 %s 不存在: %w", dir, os.ErrNotExist)
		}
		release, acquired, err := platform.TryDirectoryLease(dir)
		if err != nil {
			return "", "", err
		}
		if !acquired {
			// 未取得租约时，其他初始化进程可能已经开始使用本次创建的目录。放弃这些目录的回滚，
			// 避免删除对方的工作路径。
			// Another initializer may already be using directories we created; clear rollback tracking so we never delete its work.
			created = nil
			return "", "", usageError("工程目录 %s 正在初始化", dir)
		}
		releases = append(releases, release)
		if err := checkProjectMetadata(dir); err != nil {
			return "", "", err
		}
	}
	for _, file := range files {
		base := packageDir
		if file.name == ".gitignore" {
			base = dest
		}
		full := filepath.Join(base, filepath.FromSlash(file.name))
		switch file.name {
		case ".gitignore":
			if _, err := os.Lstat(full); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", "", err
			}
		case "kaede.toml":
			if err := checkProjectMetadata(base); err != nil {
				return "", "", err
			}
		}
		if dir := filepath.Dir(full); dir != base {
			if err := ensureProjectDirectory(dir, &created); err != nil {
				return "", "", err
			}
		}
		made, err := platform.CreateFile(full, templateBytes(file.body), 0o644)
		if made {
			created = append(created, full)
		}
		if err != nil {
			if file.name == ".gitignore" && errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", fmt.Errorf("无法创建 %s: %w", full, err)
		}
	}
	// 发布根清单前再次检查工程元数据。清单是其他命令发现工程的入口，
	// 只有其他模板文件就绪后才能创建。
	// Re-check project metadata before publishing the root manifest, which acts as the commit marker for discovery.
	if err := checkProjectMetadata(dest); err != nil {
		return "", "", err
	}
	manifestPath := filepath.Join(dest, "kaede.toml")
	committed, err = platform.CreateFile(manifestPath, templateBytes(manifest), 0o644)
	if err != nil {
		return "", "", fmt.Errorf("无法发布 %s: %w", manifestPath, err)
	}
	return dest, name, nil
}

// ensureProjectDirectory 递归补齐缺失的父目录并记录本次真正创建的路径。
// 并发创建成功的目录经复核后可用，但不属于本次回滚范围。
// ensureProjectDirectory recursively creates missing parent directories and records only those created by this call.
// Directories created concurrently are accepted after verification and excluded from rollback.
func ensureProjectDirectory(dir string, created *[]string) error {
	exists, err := platform.DirectoryExists(dir)
	if err != nil || exists {
		return err
	}
	err = os.Mkdir(dir, 0o755)
	parent := filepath.Dir(dir)
	if errors.Is(err, os.ErrNotExist) && dir != parent {
		if err := ensureProjectDirectory(parent, created); err != nil {
			return err
		}
		err = os.Mkdir(dir, 0o755)
	}
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			exists, statErr := platform.DirectoryExists(dir)
			if exists || statErr != nil {
				return statErr
			}
		}
		return err
	}
	*created = append(*created, dir)
	return nil
}

// checkProjectMetadata 在初始化前检查清单和锁文件，任一路径已存在就拒绝创建，
// 避免接管已有工程。
// checkProjectMetadata rejects initialization if kaede.toml or kaede.lock already exists to avoid overwriting an existing project.
func checkProjectMetadata(dest string) error {
	for _, name := range []string{"kaede.toml", "kaede.lock"} {
		path := filepath.Join(dest, name)
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s 已存在: %w", path, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// initPackageName 尽量保留现有目录名，替换不合法的字符片段并再次校验，
// 仍不可用时才采用固定的默认包名。
// initPackageName sanitizes an existing directory name into a valid package name, falling back to "project" if still invalid.
func initPackageName(name string) string {
	if model.ValidName(name) {
		return name
	}
	parts := strings.FieldsFunc(name, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.')
	})
	name = strings.Trim(strings.Join(parts, "-"), "-_.")
	if !model.ValidName(name) {
		return "project"
	}
	return name
}

// templateBytes 将模板文本统一为 LF 换行，避免生成内容受宿主检出代码时的换行设置影响。
// templateBytes normalizes line endings to LF so generated files are independent of host checkout settings.
func templateBytes(body string) []byte {
	return []byte(strings.ReplaceAll(body, "\r\n", "\n"))
}
