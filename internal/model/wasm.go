package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// WASICapabilities 只声明模块可请求的变量名和目录槽位。
// 宿主上的实际路径和变量值在执行时绑定。
type WASICapabilities struct {
	Env    []string `json:"env,omitempty" toml:"env,omitempty"`
	Read   []string `json:"read,omitempty" toml:"read,omitempty"`
	Write  []string `json:"write,omitempty" toml:"write,omitempty"`
	Manage []string `json:"manage,omitempty" toml:"manage,omitempty"`
}

// WASIPermissions 区分运行必需的授权与可缺省的授权，二者共用同一套名称约束。
type WASIPermissions struct {
	Required WASICapabilities `json:"required" toml:"required,omitempty"`
	Optional WASICapabilities `json:"optional" toml:"optional,omitempty"`
}

// wasiVariable 只允许声明环境变量名称。实际取值由宿主运行时按授权提供，
// 不随应用描述一起分发。
var wasiVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// wasiDirectory 描述应用可请求的目录槽位名，使用受限的短名称，
// 实际宿主路径在启动时另行绑定。
var wasiDirectory = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Validate 在必需与可选声明间统一查重。环境变量和目录分别计名，
// 同一目录槽位不能以不同大小写重复出现在读、写或管理权限中。
func (p WASIPermissions) Validate() error {
	names := map[string]bool{}
	for _, caps := range []WASICapabilities{p.Required, p.Optional} {
		for _, v := range caps.Env {
			k := "env:" + strings.ToUpper(v)
			if names[k] || !wasiVariable.MatchString(v) {
				return fmt.Errorf("invalid or repeated environment permission %q", v)
			}
			names[k] = true
		}
		for _, v := range slices.Concat(caps.Read, caps.Write, caps.Manage) {
			k := "dir:" + strings.ToUpper(v)
			if names[k] || !wasiDirectory.MatchString(v) {
				return fmt.Errorf("invalid or repeated directory permission %q", v)
			}
			names[k] = true
		}
	}
	if len(names) > 64 {
		return fmt.Errorf("too many permissions")
	}
	return nil
}
