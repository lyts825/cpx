package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// WASICapabilities names guest slots, never physical host paths or values.
type WASICapabilities struct {
	Env    []string `json:"env,omitempty" toml:"env,omitempty"`
	Read   []string `json:"read,omitempty" toml:"read,omitempty"`
	Write  []string `json:"write,omitempty" toml:"write,omitempty"`
	Manage []string `json:"manage,omitempty" toml:"manage,omitempty"`
}

type WASIPermissions struct {
	Required WASICapabilities `json:"required" toml:"required,omitempty"`
	Optional WASICapabilities `json:"optional" toml:"optional,omitempty"`
}

var wasiVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var wasiDirectory = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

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
