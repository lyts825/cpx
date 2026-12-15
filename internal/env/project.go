package env

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

func Toolchain(cache string, tools *toolchain.Tools) envshim.Toolchain {
	tools = tools.WithCompilerDefaults()
	r := envshim.Toolchain{Digest: tools.ID, Flavor: tools.Flavor, CompilerTarget: tools.CompilerTarget, CacheDir: cache}
	if filepath.Clean(tools.Root) != filepath.Join(cache, "toolchains", tools.ID) && !(tools.Target == model.MSVCTarget && filepath.Clean(tools.Root) == filepath.Join(cache, "msvc-toolchains", tools.ID)) {
		r.Root = tools.Root
	}
	relative := func(file string) string {
		rel, _ := filepath.Rel(tools.Root, file)
		return filepath.ToSlash(rel)
	}
	record := func(file string, args []string) envshim.Tool {
		out := envshim.Tool{Path: relative(file)}
		for _, arg := range args {
			for _, root := range []string{tools.Root, filepath.ToSlash(tools.Root)} {
				arg = strings.ReplaceAll(arg, root, "${TOOLCHAIN_ROOT}")
			}
			out.Args = append(out.Args, arg)
		}
		return out
	}
	r.CC, r.CXX, r.AR = record(tools.CC, tools.CCArgs), record(tools.CXX, tools.CXXArgs), record(tools.AR, tools.ARArgs)
	if tools.Flavor == "zig" {
		r.Linker = record(tools.CC, []string{"ld.lld"})
	} else if tools.Linker != "" {
		r.Linker = record(tools.Linker, nil)
	} else {
		r.Linker = envshim.Tool{Path: "bin/ld.lld.exe"}
	}
	for _, dir := range tools.RuntimeDirs {
		r.RuntimeDirs = append(r.RuntimeDirs, relative(dir))
	}
	return r
}

// Project completes and publishes an export staged under the transaction root.
func (tx Transaction) Project(ctx context.Context, stage string, m envshim.Metadata, tools *toolchain.Tools,
	executable string, state map[string][]byte, inputs map[string]model.ComponentEvidence, guard func(func() error) error) error {
	m.Generation, m.FilesSHA256 = "", ""
	if err := platform.WriteFile(filepath.Join(stage, ".cpx-stage"), []byte(filepath.Base(stage)), 0600); err != nil {
		return err
	}
	if err := rewriteInstallation(stage, &m); err != nil {
		return err
	}
	installation, err := envshim.LoadInstallation(stage, m)
	if err != nil {
		return err
	}
	for _, name := range []string{"pkgs", "bin", "lib"} {
		if err := os.MkdirAll(filepath.Join(stage, name), 0o755); err != nil {
			return err
		}
	}
	if m.Layout == "flat" {
		if err := flatHeaders(ctx, stage, envshim.PublicClosure(envshim.Index(installation), m.DirectComponents)); err != nil {
			return err
		}
	}
	if err := addRuntime(stage, m, tools); err != nil {
		return err
	}
	if err := createGeneration(ctx, stage, &m, &installation, inputs); err != nil {
		return err
	}
	if err := installShims(stage, executable, m.Toolchain.Flavor); err != nil {
		return err
	}
	if err := writeBatchDeactivate(stage, m); err != nil {
		return err
	}
	if err := writeGlue(stage, m, installation); err != nil {
		return err
	}
	for _, item := range []struct{ shell, name string }{
		{"bash", "activate"}, {"fish", "activate.fish"}, {"powershell", "activate.ps1"}, {"cmd", "activate.bat"},
	} {
		body, err := Activation(item.shell, "", m)
		if err != nil {
			return err
		}
		if item.shell == "powershell" {
			body = "\ufeff" + body
		}
		if err := platform.WriteFile(filepath.Join(stage, item.name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := writeInventory(ctx, stage, &m); err != nil {
		return err
	}
	if err := tx.publish(ctx, stage, m, state, guard); err != nil {
		return err
	}
	if m.Kind == "ephemeral" {
		now := time.Now()
		return os.Chtimes(filepath.Join(tx.Root, envshim.MetadataFile), now, now)
	}
	return Register(ctx, m.Toolchain.CacheDir, tx.Root, m, installation.Components...)
}

func rewriteInstallation(stage string, m *envshim.Metadata) error {
	include := filepath.Join(stage, "include")
	if present, err := exists(include); err != nil {
		return err
	} else if present {
		if err := platform.PublishNewDirectory(include, filepath.Join(stage, "pkgs")); err != nil {
			return err
		}
	}
	filename := filepath.Join(stage, filepath.FromSlash(envshim.InstallFile))
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return err
	}
	var components []map[string]json.RawMessage
	if err := json.Unmarshal(document["components"], &components); err != nil {
		return err
	}
	for _, c := range components {
		var iface map[string]json.RawMessage
		if err := json.Unmarshal(c["interface"], &iface); err != nil {
			return err
		}
		var dirs []string
		if err := json.Unmarshal(iface["IncludeDirs"], &dirs); err != nil {
			return err
		}
		for i, dir := range dirs {
			dirs[i] = "pkgs/" + strings.TrimPrefix(dir, "include/")
		}
		iface["IncludeDirs"], _ = json.Marshal(dirs)
		c["interface"], _ = json.Marshal(iface)
	}
	document["components"], _ = json.Marshal(components)
	data, err = json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	m.InstallSHA256 = envshim.Digest(data)
	if err := platform.WriteFile(filename, data, 0o644); err != nil {
		return err
	}
	return nil
}

func rewriteReceipt(stage string, m *envshim.Metadata, mapping map[string]string) error {
	// The SDK receipt is retained with the projected install identity.
	file := filepath.Join(stage, "share", "cpx", "build-receipt.json")
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(data, &receipt); err != nil {
		return err
	}
	receipt["install_sha256"], _ = json.Marshal(m.InstallSHA256)
	if raw := receipt["generated_headers"]; raw != nil {
		var headers []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &headers); err != nil {
			return err
		}
		for _, header := range headers {
			var name string
			if json.Unmarshal(header["install_path"], &name) == nil && strings.HasPrefix(name, "include/") {
				projected := mapping["pkgs/"+strings.TrimPrefix(name, "include/")]
				if projected == "" {
					return fmt.Errorf("ENV_CORRUPT: missing generated header %q", name)
				}
				header["install_path"], _ = json.Marshal(projected)
			}
		}
		receipt["generated_headers"], _ = json.Marshal(headers)
	}
	data, err = json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return platform.WriteFile(file, append(data, '\n'), 0o644)
}

func flatHeaders(ctx context.Context, root string, components []envshim.Component) error {
	include := filepath.Join(root, "include")
	if err := os.MkdirAll(include, 0o755); err != nil {
		return err
	}
	seen := make(map[string]string)
	for _, c := range components {
		for _, name := range c.Interface.IncludeDirs {
			dir := filepath.Join(root, filepath.FromSlash(name))
			err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if !entry.Type().IsRegular() {
					return fmt.Errorf("ENV_CORRUPT: 非普通头文件 %s", file)
				}
				rel, err := filepath.Rel(dir, file)
				if err != nil {
					return err
				}
				key := strings.ToLower(rel)
				if prior, present := seen[key]; present {
					same, err := equalFiles(prior, file)
					if err != nil {
						return err
					}
					if !same {
						return fmt.Errorf("ENV_HEADER_CONFLICT: %s 来自 %s 和 %s", rel, prior, file)
					}
					return nil
				}
				seen[key] = file
				return copyFile(file, filepath.Join(include, rel), 0o644)
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func addRuntime(stage string, m envshim.Metadata, tools *toolchain.Tools) error {
	if runtime.GOOS == "windows" {
		for _, dir := range tools.RuntimeDirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				lower := strings.ToLower(entry.Name())
				if entry.Type().IsRegular() && strings.HasSuffix(lower, ".dll") && lower != "libclang_rt.asan_dynamic-x86_64.dll" {
					relative, err := filepath.Rel(tools.Root, filepath.Join(dir, entry.Name()))
					if err != nil {
						return err
					}
					source, ok := tools.VerifiedFile(filepath.ToSlash(relative))
					if !ok {
						return fmt.Errorf("ARTIFACT_UNTRUSTED: 工具链运行库未纳入验证 %s", relative)
					}
					if err := copyRuntime(source, filepath.Join(stage, "bin", entry.Name())); err != nil {
						return err
					}
				}
			}
		}
	} else if runtime.GOOS == "linux" && m.CXXRuntime == "shared" {
		dest := filepath.Join(stage, "lib", "libcpx-cxx.so")
		for _, dir := range tools.RuntimeDirs {
			source := filepath.Join(dir, "libcpx-cxx.so")
			if _, err := os.Stat(source); err == nil {
				return copyRuntime(source, dest)
			}
		}
		return fmt.Errorf("ENV_TOOLCHAIN_MISSING: 缺少 libcpx-cxx.so")
	}
	return nil
}

func copyRuntime(source, dest string) error {
	if present, err := exists(dest); err != nil {
		return err
	} else if present {
		same, err := equalFiles(source, dest)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("RUNTIME_NAME_CONFLICT: %s", dest)
		}
		return nil
	}
	return copyFile(source, dest, 0o755)
}

func checksum(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), errors.Join(err, f.Close())
}
