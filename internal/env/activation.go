package env

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/envshim"
	"cpx/internal/platform"
)

func BuildChildEnv(root string, m envshim.Metadata, current []string, runtimePath bool) []string {
	value := func(name string) string { return envshim.Value(current, name) }
	values := map[string]string{
		"CPX_ENV": root,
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

func activationVars(isolation string) []string {
	vars := []string{"CPX_ENV", "PATH", "CC", "CXX", "AR", "CMAKE_TOOLCHAIN_FILE", "CMAKE_PREFIX_PATH", "PKG_CONFIG_PATH"}
	if isolation == "strict" {
		vars = append(vars, "PKG_CONFIG_LIBDIR")
		vars = append(vars, envshim.HostVariables...)
	}
	return vars
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func psQuote(s string) string    { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func fishQuote(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

func Activation(shell, root string, m envshim.Metadata) (string, error) {
	vars := activationVars(m.Isolation)
	var b strings.Builder
	switch shell {
	case "bash", "zsh":
		b.WriteString("if [ \"${_CPX_ACTIVE-}\" = 1 ] && command -v deactivate >/dev/null 2>&1; then deactivate nondestructive; fi\n")
		b.WriteString("deactivate() {\n")
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "  if [ \"${_CPX_OLD_HAS_%[1]s-}\" = 1 ]; then %[1]s=\"$_CPX_OLD_%[1]s\"; export %[1]s; else unset %[1]s; fi\n  unset _CPX_OLD_HAS_%[1]s _CPX_OLD_%[1]s\n", v)
		}
		b.WriteString("  unset _CPX_ACTIVE\n  if [ \"${1-}\" != nondestructive ]; then unset -f deactivate; fi\n}\n")
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "if [ \"${%[1]s+x}\" = x ]; then _CPX_OLD_HAS_%[1]s=1; _CPX_OLD_%[1]s=\"$%[1]s\"; fi\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "CPX_ENV=%s\n", shellQuote(root))
		} else {
			b.WriteString("if [ -n \"${BASH_VERSION-}\" ]; then _cpx_src=\"${BASH_SOURCE[0]}\"; else _cpx_src=\"${(%):-%N}\"; fi\n")
			b.WriteString("CPX_ENV=$(CDPATH= cd -- \"$(dirname -- \"$_cpx_src\")\" && pwd -P)\nunset _cpx_src\n")
		}
		b.WriteString("export CPX_ENV\nexport PATH=\"$CPX_ENV/bin${PATH:+:$PATH}\"\nexport CC=\"$CPX_ENV/bin/cc\" CXX=\"$CPX_ENV/bin/c++\" AR=\"$CPX_ENV/bin/ar\"\n")
		b.WriteString("export CMAKE_TOOLCHAIN_FILE=\"$CPX_ENV/lib/cmake/cpx-toolchain.cmake\"\nexport CMAKE_PREFIX_PATH=\"$CPX_ENV${CMAKE_PREFIX_PATH:+:$CMAKE_PREFIX_PATH}\"\n")
		if m.Isolation == "strict" {
			fmt.Fprintf(&b, "export PKG_CONFIG_LIBDIR=\"$CPX_ENV/lib/pkgconfig\"\nunset PKG_CONFIG_PATH %s\n", strings.Join(envshim.HostVariables, " "))
		} else {
			b.WriteString("export PKG_CONFIG_PATH=\"$CPX_ENV/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}\"\n")
		}
		fmt.Fprintf(&b, "if [ -z \"${CPX_ENV_DISABLE_PROMPT-}\" ]; then PS1=%s\"${PS1-}\"; fi\n_CPX_ACTIVE=1\n", shellQuote("(cpx:"+m.Prompt+") "))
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
			fmt.Fprintf(&b, "$env:CPX_ENV = %s\n", psQuote(root))
		} else {
			b.WriteString("$env:CPX_ENV = $PSScriptRoot\n")
		}
		b.WriteString("$sep = [IO.Path]::PathSeparator\n$bin = Join-Path $env:CPX_ENV bin\n$ext = if ([IO.Path]::DirectorySeparatorChar -eq '\\') { '.exe' } else { '' }\n")
		b.WriteString("$env:PATH = $bin + $(if ($env:PATH) { $sep + $env:PATH })\n$env:CC = Join-Path $bin ('cc' + $ext)\n$env:CXX = Join-Path $bin ('c++' + $ext)\n$env:AR = Join-Path $bin ('ar' + $ext)\n")
		b.WriteString("$env:CMAKE_TOOLCHAIN_FILE = Join-Path $env:CPX_ENV 'lib/cmake/cpx-toolchain.cmake'\n$env:CMAKE_PREFIX_PATH = $env:CPX_ENV + $(if ($env:CMAKE_PREFIX_PATH) { $sep + $env:CMAKE_PREFIX_PATH })\n")
		if m.Isolation == "strict" {
			b.WriteString("$env:PKG_CONFIG_LIBDIR = Join-Path $env:CPX_ENV 'lib/pkgconfig'\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "Remove-Item Env:%s -ErrorAction SilentlyContinue\n", v)
			}
		} else {
			b.WriteString("$env:PKG_CONFIG_PATH = (Join-Path $env:CPX_ENV 'lib/pkgconfig') + $(if ($env:PKG_CONFIG_PATH) { $sep + $env:PKG_CONFIG_PATH })\n")
		}
		fmt.Fprintf(&b, "if (-not $env:CPX_ENV_DISABLE_PROMPT) { $global:_CPX_OLD_PROMPT = (Get-Item Function:prompt).ScriptBlock; $global:_CPX_PROMPT = %s; function global:prompt { $global:_CPX_PROMPT + (& $global:_CPX_OLD_PROMPT) } }\n$env:_CPX_ACTIVE = '1'\n", psQuote("(cpx:"+m.Prompt+") "))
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
			fmt.Fprintf(&b, "set -gx CPX_ENV %s\n", fishQuote(root))
		} else {
			b.WriteString("set -gx CPX_ENV (realpath (dirname (status filename)))\n")
		}
		b.WriteString("set -gx PATH \"$CPX_ENV/bin\" $PATH\nset -gx CC \"$CPX_ENV/bin/cc\"\nset -gx CXX \"$CPX_ENV/bin/c++\"\nset -gx AR \"$CPX_ENV/bin/ar\"\nset -gx CMAKE_TOOLCHAIN_FILE \"$CPX_ENV/lib/cmake/cpx-toolchain.cmake\"\nset -gx CMAKE_PREFIX_PATH \"$CPX_ENV\" $CMAKE_PREFIX_PATH\n")
		if m.Isolation == "strict" {
			b.WriteString("set -gx PKG_CONFIG_LIBDIR \"$CPX_ENV/lib/pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "set -e %s\n", v)
			}
		} else {
			b.WriteString("set -gx PKG_CONFIG_PATH \"$CPX_ENV/lib/pkgconfig\" $PKG_CONFIG_PATH\n")
		}
		fmt.Fprintf(&b, "if not set -q CPX_ENV_DISABLE_PROMPT; and functions -q fish_prompt\n  functions -c fish_prompt _cpx_old_prompt\n  function fish_prompt\n    printf '%%s' %s\n    _cpx_old_prompt\n  end\nend\nset -g _CPX_ACTIVE 1\n", fishQuote("(cpx:"+m.Prompt+") "))
	case "cmd":
		if root != "" {
			return fmt.Sprintf("@call \"%s\"\r\n", strings.ReplaceAll(filepath.Join(root, "activate.bat"), "%", "%%")), nil
		}
		b.WriteString("@if defined _CPX_ACTIVE call \"%CPX_ENV%\\bin\\deactivate.bat\" nondestructive\n")
		for _, v := range append(vars, "PROMPT") {
			fmt.Fprintf(&b, "@if defined %[1]s set \"_CPX_OLD_HAS_%[1]s=1\"\n@set \"_CPX_OLD_%[1]s=%%%[1]s%%\"\n", v)
		}
		b.WriteString("@set \"CPX_ENV=%~dp0\"\n@set \"CPX_ENV=%CPX_ENV:~0,-1%\"\n@set \"PATH=%CPX_ENV%\\bin;%PATH%\"\n@set \"CC=%CPX_ENV%\\bin\\cc.exe\"\n@set \"CXX=%CPX_ENV%\\bin\\c++.exe\"\n@set \"AR=%CPX_ENV%\\bin\\ar.exe\"\n@set \"CMAKE_TOOLCHAIN_FILE=%CPX_ENV%\\lib\\cmake\\cpx-toolchain.cmake\"\n@set \"CMAKE_PREFIX_PATH=%CPX_ENV%;%CMAKE_PREFIX_PATH%\"\n")
		if m.Isolation == "strict" {
			b.WriteString("@set \"PKG_CONFIG_LIBDIR=%CPX_ENV%\\lib\\pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "@set \"%s=\"\n", v)
			}
		} else {
			b.WriteString("@set \"PKG_CONFIG_PATH=%CPX_ENV%\\lib\\pkgconfig;%PKG_CONFIG_PATH%\"\n")
		}
		prompt := strings.ReplaceAll(m.Prompt, "%", "%%")
		fmt.Fprintf(&b, "@if not defined CPX_ENV_DISABLE_PROMPT set \"PROMPT=(cpx:%s) %%PROMPT%%\"\n@set \"_CPX_ACTIVE=1\"\n", prompt)
		return strings.ReplaceAll(b.String(), "\n", "\r\n"), nil
	default:
		return "", fmt.Errorf("USAGE: 不支持的 Shell %q", shell)
	}
	return b.String(), nil
}

func writeBatchDeactivate(root string, m envshim.Metadata) error {
	var b strings.Builder
	for _, v := range append(activationVars(m.Isolation), "PROMPT") {
		fmt.Fprintf(&b, "@if defined _CPX_OLD_HAS_%[1]s (set \"%[1]s=%%_CPX_OLD_%[1]s%%\") else set \"%[1]s=\"\r\n@set \"_CPX_OLD_HAS_%[1]s=\"\r\n@set \"_CPX_OLD_%[1]s=\"\r\n", v)
	}
	b.WriteString("@set \"_CPX_ACTIVE=\"\r\n")
	return platform.WriteFile(filepath.Join(root, "bin", "deactivate.bat"), []byte(b.String()), 0o644)
}
