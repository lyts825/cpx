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

	"cpx/internal/model"
	"cpx/internal/platform"
)

var projectName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

type templateFile struct{ name, body string }

type projectTemplate struct {
	kind, edition             string
	useC, workspace           bool
	script, portable, threads bool
}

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

const templateResolveTargets = `resolve-targets = [
  { target = "x86_64-w64-windows-gnu" },
  { target = "x86_64-unknown-linux-gnu" },
]
`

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
    puts("Hello from cpx script!");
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
    std::cout << "Hello from cpx script!\n";
}
`, template.edition)
	}
	if _, err := platform.CreateFile(dest, templateBytes(body), 0o644); err != nil {
		return "", fmt.Errorf("无法创建脚本 %s: %w", dest, err)
	}
	return dest, nil
}

func createProject(path string, template projectTemplate) (string, string, error) {
	return writeProjectTemplate(path, template, true)
}

func initProject(path string, template projectTemplate) (string, string, error) {
	return writeProjectTemplate(path, template, false)
}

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
	if template.workspace {
		member := "app"
		if template.kind != "bin" {
			member = "lib"
		}
		packageDir = filepath.Join(dest, member)
		directories = append(directories, packageDir)
		files = append(files, templateFile{"cpx.toml", manifest})
		manifest = template.workspaceHeader(member)
	}
	files = append(files, templateFile{".gitignore", ".cpx/\n"})

	var created []string
	var releases []func() error
	var committed bool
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
			// The owner may already be using directories created by this attempt.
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
		case "cpx.toml":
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
	if err := checkProjectMetadata(dest); err != nil {
		return "", "", err
	}
	manifestPath := filepath.Join(dest, "cpx.toml")
	committed, err = platform.CreateFile(manifestPath, templateBytes(manifest), 0o644)
	if err != nil {
		return "", "", fmt.Errorf("无法发布 %s: %w", manifestPath, err)
	}
	return dest, name, nil
}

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

func checkProjectMetadata(dest string) error {
	for _, name := range []string{"cpx.toml", "cpx.lock"} {
		path := filepath.Join(dest, name)
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s 已存在: %w", path, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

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

func templateBytes(body string) []byte {
	return []byte(strings.ReplaceAll(body, "\r\n", "\n"))
}
