package build

import (
	"fmt"
	"path/filepath"
)

// idePCHCommand 为编译数据库生成独立的预编译头命令。按语言、目录、参数和特性分配输出，
// 避免互相覆盖。
func idePCHCommand(opt Options, p *plan, u *unit, source, base string) compileCommand {
	language := pchLanguage(source) + "-header"
	tool, flags := compileLanguageFlags(opt, p, u, source, language, true)
	flags = pchSerializationFlags(flags)
	key := digest(fmt.Sprintf("%q\n%q\n%q", []string{u.key, u.dir, u.pch, p.runtime, tool}, flags, u.compileFeatures))
	output := filepath.Join(base, "pch", key[:24], "header.pch")
	return compileCommand{Directory: u.dir, File: u.pch, Output: output,
		Arguments: append([]string{tool}, compileArguments(flags, u.pch, output, "")...)}
}
