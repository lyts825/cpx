package env

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/platform"
)

// BuildChildEnv 为子进程生成环境副本。将当前工具入口放到搜索路径前端，
// 严格隔离时移除宿主编译和包查找覆盖项。
func BuildChildEnv(root string, m envshim.Metadata, current []string, runtimePath bool) []string {
	value := func(name string) string { return envshim.Value(current, name) }
	values := map[string]string{
		"KAEDE_ENV": root,
		"PATH":    envshim.Prepend(filepath.Join(root, "bin"), value("PATH")),
		"CC":      envshim.Program(root, "cc"), "CXX": envshim.Program(root, "c++"), "AR": envshim.Program(root, "ar"),
		"CMAKE_TOOLCHAIN_FILE": filepath.Join(root, "lib", "cmake", "cpx-toolchain.cmake"),
		"CMAKE_PREFIX_PATH":    envshim.Prepend(root, value("CMAKE_PREFIX_PATH")),
	}
	pc := filepath.Join(root, "lib", "pkgconfig")
	var remove []string
	if m.Isolation == "strict" {
		values["PKG_CONFIG_LIBDIR"] = pc
		remove = append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...)
	} else {
		values["PKG_CONFIG_PATH"] = envshim.Prepend(pc, value("PKG_CONFIG_PATH"))
	}
	// 仅当调用方需要运行时路径且环境中确有 Linux 共享库时才修改动态库搜索顺序。
	if runtimePath && strings.Contains(m.Target, "linux") {
		lib := filepath.Join(root, "lib")
		entries, _ := os.ReadDir(lib)
		for _, entry := range entries {
			if !entry.IsDir() && (strings.HasSuffix(entry.Name(), ".so") || strings.Contains(entry.Name(), ".so.")) {
				values["LD_LIBRARY_PATH"] = envshim.Prepend(lib, value("LD_LIBRARY_PATH"))
				break
			}
		}
	}
	return envshim.UpdateEnvironment(current, values, remove)
}

// activationVars 列出激活时会写入或清除的变量，退出时需一并还原，
// 包括严格模式临时屏蔽的宿主设置。
func activationVars(isolation string) []string {
	vars := []string{"KAEDE_ENV", "PATH", "CC", "CXX", "AR", "CMAKE_TOOLCHAIN_FILE", "CMAKE_PREFIX_PATH", "PKG_CONFIG_PATH"}
	if isolation == "strict" {
		vars = append(vars, "PKG_CONFIG_LIBDIR")
		vars = append(vars, envshim.HostVariables...)
	}
	return vars
}

// shellQuote 将值作为 Bash 或 Zsh 的单引号字面量写出，遇到内嵌单引号时切换引用方式。
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

// psQuote 按 PowerShell 的单引号字面量规则把内部单引号写成两个。
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// fishQuote 在 fish 的单引号字符串中同时转义反斜杠与单引号，避免路径和提示符被错误解析。
func fishQuote(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

// Activation 按目标 Shell 生成激活脚本。指定 root 时可直接在当前会话求值，
// 留空时由脚本自身位置推导根目录。
func Activation(shell, root string, m envshim.Metadata) (string, error) {
	vars := activationVars(m.Isolation)
	var b strings.Builder
	switch shell {
	case "bash", "zsh":
		b.WriteString("if [ \"${_CPX_ACTIVE-}\" = 1 ] && command -v deactivate >/dev/null 2>&1; then deactivate nondestructive; fi\n")
		b.WriteString("deactivate() {\n")
		// 分别记录变量是否存在及原值，退出时才能区分原本未定义和已定义为空串的变量。
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "  if [ \"${_CPX_OLD_HAS_%[1]s-}\" = 1 ]; then %[1]s=\"$_CPX_OLD_%[1]s\"; export %[1]s; else unset %[1]s; fi\n  unset _CPX_OLD_HAS_%[1]s _CPX_OLD_%[1]s\n", v)
		}
		b.WriteString("  unset _CPX_ACTIVE\n  if [ \"${1-}\" != nondestructive ]; then unset -f deactivate; fi\n}\n")
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "if [ \"${%[1]s+x}\" = x ]; then _CPX_OLD_HAS_%[1]s=1; _CPX_OLD_%[1]s=\"$%[1]s\"; fi\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "KAEDE_ENV=%s\n", shellQuote(root))
		} else {
			b.WriteString("if [ -n \"${BASH_VERSION-}\" ]; then _cpx_src=\"${BASH_SOURCE[0]}\"; else _cpx_src=\"${(%):-%N}\"; fi\n")
			b.WriteString("KAEDE_ENV=$(CDPATH= cd -- \"$(dirname -- \"$_cpx_src\")\" && pwd -P)\nunset _cpx_src\n")
		}
		b.WriteString("export KAEDE_ENV\nexport PATH=\"$KAEDE_ENV/bin${PATH:+:$PATH}\"\nexport CC=\"$KAEDE_ENV/bin/cc\" CXX=\"$KAEDE_ENV/bin/c++\" AR=\"$KAEDE_ENV/bin/ar\"\n")
		b.WriteString("export CMAKE_TOOLCHAIN_FILE=\"$KAEDE_ENV/lib/cmake/cpx-toolchain.cmake\"\nexport CMAKE_PREFIX_PATH=\"$KAEDE_ENV${CMAKE_PREFIX_PATH:+:$CMAKE_PREFIX_PATH}\"\n")
		if m.Isolation == "strict" {
			fmt.Fprintf(&b, "export PKG_CONFIG_LIBDIR=\"$KAEDE_ENV/lib/pkgconfig\"\nunset PKG_CONFIG_PATH %s\n", strings.Join(envshim.HostVariables, " "))
		} else {
			b.WriteString("export PKG_CONFIG_PATH=\"$KAEDE_ENV/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}\"\n")
		}
		fmt.Fprintf(&b, "if [ -z \"${KAEDE_ENV_DISABLE_PROMPT-}\" ]; then PS1=%s\"${PS1-}\"; fi\n_CPX_ACTIVE=1\n", shellQuote("(cpx:"+m.Prompt+") "))
	case "powershell":
		b.WriteString("if ($env:_CPX_ACTIVE -eq '1' -and (Get-Command deactivate -CommandType Function -ErrorAction SilentlyContinue)) { deactivate nondestructive }\n")
		b.WriteString("function global:deactivate([string] $mode) {\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "  if ($env:_CPX_OLD_HAS_%[1]s -eq '1') { $env:%[1]s = $env:_CPX_OLD_%[1]s } else { Remove-Item Env:%[1]s -ErrorAction SilentlyContinue }; Remove-Item Env:_CPX_OLD_HAS_%[1]s,Env:_CPX_OLD_%[1]s -ErrorAction SilentlyContinue\n", v)
		}
		b.WriteString("  if ($global:_CPX_OLD_PROMPT) { Set-Item Function:global:prompt $global:_CPX_OLD_PROMPT; Remove-Variable -Name _CPX_OLD_PROMPT,_CPX_PROMPT -Scope Global -ErrorAction SilentlyContinue }\n  Remove-Item Env:_CPX_ACTIVE -ErrorAction SilentlyContinue\n  if ($mode -ne 'nondestructive') { Remove-Item Function:global:deactivate -ErrorAction SilentlyContinue }\n}\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "if (Test-Path Env:%[1]s) { $env:_CPX_OLD_HAS_%[1]s = '1'; $env:_CPX_OLD_%[1]s = $env:%[1]s }\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "$env:KAEDE_ENV = %s\n", psQuote(root))
		} else {
			b.WriteString("$env:KAEDE_ENV = $PSScriptRoot\n")
		}
		b.WriteString("$sep = [IO.Path]::PathSeparator\n$bin = Join-Path $env:KAEDE_ENV bin\n$ext = if ([IO.Path]::DirectorySeparatorChar -eq '\\') { '.exe' } else { '' }\n")
		b.WriteString("$env:PATH = $bin + $(if ($env:PATH) { $sep + $env:PATH })\n$env:CC = Join-Path $bin ('cc' + $ext)\n$env:CXX = Join-Path $bin ('c++' + $ext)\n$env:AR = Join-Path $bin ('ar' + $ext)\n")
		b.WriteString("$env:CMAKE_TOOLCHAIN_FILE = Join-Path $env:KAEDE_ENV 'lib/cmake/cpx-toolchain.cmake'\n$env:CMAKE_PREFIX_PATH = $env:KAEDE_ENV + $(if ($env:CMAKE_PREFIX_PATH) { $sep + $env:CMAKE_PREFIX_PATH })\n")
		if m.Isolation == "strict" {
			b.WriteString("$env:PKG_CONFIG_LIBDIR = Join-Path $env:KAEDE_ENV 'lib/pkgconfig'\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "Remove-Item Env:%s -ErrorAction SilentlyContinue\n", v)
			}
		} else {
			b.WriteString("$env:PKG_CONFIG_PATH = (Join-Path $env:KAEDE_ENV 'lib/pkgconfig') + $(if ($env:PKG_CONFIG_PATH) { $sep + $env:PKG_CONFIG_PATH })\n")
		}
		fmt.Fprintf(&b, "if (-not $env:KAEDE_ENV_DISABLE_PROMPT) { $global:_CPX_OLD_PROMPT = (Get-Item Function:prompt).ScriptBlock; $global:_CPX_PROMPT = %s; function global:prompt { $global:_CPX_PROMPT + (& $global:_CPX_OLD_PROMPT) } }\n$env:_CPX_ACTIVE = '1'\n", psQuote("(cpx:"+m.Prompt+") "))
	case "fish":
		b.WriteString("if set -q _CPX_ACTIVE; and functions -q deactivate\n  deactivate nondestructive\nend\nfunction deactivate\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "  if set -q _CPX_OLD_HAS_%[1]s\n    set -gx %[1]s $_CPX_OLD_%[1]s\n  else\n    set -e %[1]s\n  end\n  set -e _CPX_OLD_HAS_%[1]s _CPX_OLD_%[1]s\n", v)
		}
		b.WriteString("  if functions -q _cpx_old_prompt\n    functions -e fish_prompt\n    functions -c _cpx_old_prompt fish_prompt\n    functions -e _cpx_old_prompt\n  end\n  set -e _CPX_ACTIVE\n  if test \"$argv[1]\" != nondestructive\n    functions -e deactivate\n  end\nend\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "if set -q %[1]s\n  set -g _CPX_OLD_HAS_%[1]s 1\n  set -g _CPX_OLD_%[1]s $%[1]s\nend\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "set -gx KAEDE_ENV %s\n", fishQuote(root))
		} else {
			b.WriteString("set -gx KAEDE_ENV (realpath (dirname (status filename)))\n")
		}
		b.WriteString("set -gx PATH \"$KAEDE_ENV/bin\" $PATH\nset -gx CC \"$KAEDE_ENV/bin/cc\"\nset -gx CXX \"$KAEDE_ENV/bin/c++\"\nset -gx AR \"$KAEDE_ENV/bin/ar\"\nset -gx CMAKE_TOOLCHAIN_FILE \"$KAEDE_ENV/lib/cmake/cpx-toolchain.cmake\"\nset -gx CMAKE_PREFIX_PATH \"$KAEDE_ENV\" $CMAKE_PREFIX_PATH\n")
		if m.Isolation == "strict" {
			b.WriteString("set -gx PKG_CONFIG_LIBDIR \"$KAEDE_ENV/lib/pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "set -e %s\n", v)
			}
		} else {
			b.WriteString("set -gx PKG_CONFIG_PATH \"$KAEDE_ENV/lib/pkgconfig\" $PKG_CONFIG_PATH\n")
		}
		fmt.Fprintf(&b, "if not set -q KAEDE_ENV_DISABLE_PROMPT; and functions -q fish_prompt\n  functions -c fish_prompt _cpx_old_prompt\n  function fish_prompt\n    printf '%%s' %s\n    _cpx_old_prompt\n  end\nend\nset -g _CPX_ACTIVE 1\n", fishQuote("(cpx:"+m.Prompt+") "))
	case "cmd":
		// 批处理依赖脚本自身位置。直接激活时转为调用已安装的脚本，路径中的百分号必须转义。
		if root != "" {
			return fmt.Sprintf("@call \"%s\"\r\n", strings.ReplaceAll(filepath.Join(root, "activate.bat"), "%", "%%")), nil
		}
		b.WriteString("@if defined _CPX_ACTIVE call \"%KAEDE_ENV%\\bin\\deactivate.bat\" nondestructive\n")
		for _, v := range append(vars, "PROMPT") {
			fmt.Fprintf(&b, "@if defined %[1]s set \"_CPX_OLD_HAS_%[1]s=1\"\n@set \"_CPX_OLD_%[1]s=%%%[1]s%%\"\n", v)
		}
		b.WriteString("@set \"KAEDE_ENV=%~dp0\"\n@set \"KAEDE_ENV=%KAEDE_ENV:~0,-1%\"\n@set \"PATH=%KAEDE_ENV%\\bin;%PATH%\"\n@set \"CC=%KAEDE_ENV%\\bin\\cc.exe\"\n@set \"CXX=%KAEDE_ENV%\\bin\\c++.exe\"\n@set \"AR=%KAEDE_ENV%\\bin\\ar.exe\"\n@set \"CMAKE_TOOLCHAIN_FILE=%KAEDE_ENV%\\lib\\cmake\\cpx-toolchain.cmake\"\n@set \"CMAKE_PREFIX_PATH=%KAEDE_ENV%;%CMAKE_PREFIX_PATH%\"\n")
		if m.Isolation == "strict" {
			b.WriteString("@set \"PKG_CONFIG_LIBDIR=%KAEDE_ENV%\\lib\\pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "@set \"%s=\"\n", v)
			}
		} else {
			b.WriteString("@set \"PKG_CONFIG_PATH=%KAEDE_ENV%\\lib\\pkgconfig;%PKG_CONFIG_PATH%\"\n")
		}
		prompt := strings.ReplaceAll(m.Prompt, "%", "%%")
		fmt.Fprintf(&b, "@if not defined KAEDE_ENV_DISABLE_PROMPT set \"PROMPT=(cpx:%s) %%PROMPT%%\"\n@set \"_CPX_ACTIVE=1\"\n", prompt)
		return strings.ReplaceAll(b.String(), "\n", "\r\n"), nil
	default:
		return "", fmt.Errorf("USAGE: 不支持的 Shell %q", shell)
	}
	return b.String(), nil
}

// writeBatchDeactivate 为 cmd 单独生成退出脚本，逐项恢复或清除激活前的变量与提示符，
// 最后移除活动标记。
func writeBatchDeactivate(root string, m envshim.Metadata) error {
	var b strings.Builder
	for _, v := range append(activationVars(m.Isolation), "PROMPT") {
		fmt.Fprintf(&b, "@if defined _CPX_OLD_HAS_%[1]s (set \"%[1]s=%%_CPX_OLD_%[1]s%%\") else set \"%[1]s=\"\r\n@set \"_CPX_OLD_HAS_%[1]s=\"\r\n@set \"_CPX_OLD_%[1]s=\"\r\n", v)
	}
	b.WriteString("@set \"_CPX_ACTIVE=\"\r\n")
	return platform.WriteFile(filepath.Join(root, "bin", "deactivate.bat"), []byte(b.String()), 0o644)
}
