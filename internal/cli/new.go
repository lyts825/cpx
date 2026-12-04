package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
)

var projectName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

type templateFile struct{ name, body string }

func templateFiles(name string, library bool) (string, []templateFile) {
	manifest := fmt.Sprintf(`format = 1

[workspace]
resolve-targets = [
  { target = "x86_64-w64-windows-gnu" },
  { target = "x86_64-unknown-linux-gnu" },
  { target = "arm64-apple-macos" },
]

[package]
name = %q
version = "0.1.0"
edition = "c++20"

[dependencies]
`, name)
	header := fmt.Sprintf(`#pragma once
#include <string_view>

inline constexpr std::string_view greeting() noexcept {
    return "Hello from %s!";
}
`, name)
	body := `#include "greeting.hpp"
#include <iostream>

int main() {
    std::cout << greeting() << '\n';
}
`
	kind, src := "bin", "src/main.cpp"
	testDeps := ""
	if library {
		kind, src = "staticlib", "src/greeting.cpp"
		header = "#pragma once\n#include <string_view>\n\nstd::string_view greeting() noexcept;\n"
		body = fmt.Sprintf(`#include "greeting.hpp"

std::string_view greeting() noexcept {
    return "Hello from %s!";
}
`, name)
		testDeps = fmt.Sprintf("dependencies = [%q]\n", name)
	}
	manifest += fmt.Sprintf(`
[[targets]]
name = %q
kind = %q
sources = [%q]
public-headers = ["include"]

[[targets]]
name = %q
kind = "test"
sources = ["tests/smoke.cpp"]
public-headers = ["include"]
%s`, name, kind, src, name+"-test", testDeps)
	return manifest, []templateFile{
		{"include/greeting.hpp", header}, {src, body},
		{"tests/smoke.cpp", `#include "greeting.hpp"

int main() {
    return greeting().empty() ? 1 : 0;
}
`},
		{".gitignore", ".cpx/\n"},
	}
}

func createProject(path string, library bool) (string, error) {
	return writeProjectTemplate(path, library, true)
}

func initProject(path string, library bool) (string, error) {
	return writeProjectTemplate(path, library, false)
}

func writeProjectTemplate(path string, library, createDirectory bool) (_ string, resultErr error) {
	dest, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	name := filepath.Base(dest)
	if createDirectory && (!projectName.MatchString(name) || !model.ValidName(name)) {
		return "", usageError("工程目录名 %q 必须以字母开头，仅使用字母、数字、- 或 _，并避开系统保留名称", name)
	}
	if !createDirectory {
		name = initPackageName(name)
	}
	manifest, files := templateFiles(name, library)
	var created []string
	var release func() error
	var committed bool
	defer func() {
		if resultErr != nil && !committed {
			for i := len(created) - 1; i >= 0; i-- {
				if err := platform.Remove(created[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
		if release != nil {
			resultErr = errors.Join(resultErr, release())
		}
	}()

	if createDirectory {
		if err := ensureProjectDirectory(dest, &created); err != nil {
			return "", err
		}
	} else if exists, err := platform.DirectoryExists(dest); err != nil {
		return "", err
	} else if !exists {
		return "", fmt.Errorf("工程目录 %s 不存在: %w", dest, os.ErrNotExist)
	}
	var acquired bool
	release, acquired, err = platform.TryDirectoryLease(dest)
	if err != nil {
		return "", err
	}
	if !acquired {
		// The owner may already be using directories created by this attempt.
		created = nil
		return "", usageError("工程目录 %s 正在初始化", dest)
	}
	if err := checkProjectMetadata(dest); err != nil {
		return "", err
	}
	for _, file := range files {
		full := filepath.Join(dest, filepath.FromSlash(file.name))
		if file.name == ".gitignore" {
			if _, err := os.Lstat(full); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		if dir := filepath.Dir(full); dir != dest {
			if err := ensureProjectDirectory(dir, &created); err != nil {
				return "", err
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
			return "", fmt.Errorf("无法创建 %s: %w", full, err)
		}
	}
	if err := checkProjectMetadata(dest); err != nil {
		return "", err
	}
	manifestPath := filepath.Join(dest, "cpx.toml")
	committed, err = platform.CreateFile(manifestPath, templateBytes(manifest), 0o644)
	if err != nil {
		return "", fmt.Errorf("无法发布 %s: %w", manifestPath, err)
	}
	return dest, nil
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
