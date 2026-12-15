package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Environment is workspace-local policy. The solver only sees its matrix
// selection. A profile, layout or local preference never changes the lock.
type Environment struct {
	Extends           string            `toml:"extends,omitempty" json:"-"`
	Target            string            `toml:"target,omitempty" json:"target,omitempty"`
	Profile           string            `toml:"profile,omitempty" json:"profile,omitempty"`
	Prebuilt          string            `toml:"prebuilt,omitempty" json:"prebuilt,omitempty"`
	Layout            string            `toml:"layout,omitempty" json:"layout,omitempty"`
	Isolation         string            `toml:"isolation,omitempty" json:"isolation,omitempty"`
	Features          []string          `toml:"features" json:"features"`
	NoDefaultFeatures *bool             `toml:"no-default-features,omitempty" json:"no_default_features,omitempty"`
	Conditions        map[string]string `toml:"conditions,omitempty" json:"conditions,omitempty"`
}

func ValidEnvironmentName(name string) bool {
	return ValidName(name) && !strings.Contains(name, ".") && len(name) <= 64 &&
		(name == "default" || !strings.EqualFold(name, "default"))
}

func (m *Manifest) validateEnvironments() error {
	seen := map[string]bool{}
	for _, name := range sortedKeys(m.Environments) {
		lower := strings.ToLower(name)
		if !ValidEnvironmentName(name) || seen[lower] {
			return fmt.Errorf("environments: invalid or duplicate name %q", name)
		}
		seen[lower] = true
		e, _, err := m.Environment(name)
		if err != nil {
			return err
		}
		if err := e.validate(m.Profiles); err != nil {
			return fmt.Errorf("environments.%s: %w", name, err)
		}
	}
	return nil
}

func (e Environment) validate(profiles map[string]Profile) error {
	if e.Target != "" && !SupportedTarget(e.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", e.Target)
	}
	if e.Profile != "" {
		if _, err := EffectiveProfile(e.Profile, profiles); err != nil {
			return err
		}
	}
	if !slices.Contains([]string{"", "auto", "only", "never"}, e.Prebuilt) {
		return fmt.Errorf("invalid prebuilt %q", e.Prebuilt)
	}
	if !slices.Contains([]string{"", "strict", "inherit"}, e.Isolation) {
		return fmt.Errorf("invalid isolation %q", e.Isolation)
	}
	if !slices.Contains([]string{"", "isolated", "flat"}, e.Layout) {
		return fmt.Errorf("invalid layout %q", e.Layout)
	}
	if err := validateNames(e.Features); err != nil {
		return fmt.Errorf("features: %w", err)
	}
	if e.NoDefaultFeatures != nil && *e.NoDefaultFeatures && slices.Contains(e.Features, "default") {
		return fmt.Errorf("features includes default with no-default-features")
	}
	return ValidateMatrixConditions(e.Conditions)
}

// Environment returns effective, independently owned values and the declaring
// environment of each field. An explicit empty feature list clears the parent.
func (m *Manifest) Environment(name string) (Environment, map[string]string, error) {
	var result Environment
	sources := map[string]string{}
	var chain []string
	seen := map[string]bool{}
	for cur := name; cur != ""; {
		if seen[cur] {
			return result, nil, fmt.Errorf("environments.%s: inheritance cycle %s -> %s", name, strings.Join(chain, " -> "), cur)
		}
		seen[cur] = true
		e, ok := m.Environments[cur]
		if !ok {
			if name == "default" && cur == name {
				break
			}
			return result, nil, fmt.Errorf("environments.%s: unknown environment %q", name, cur)
		}
		chain = append(chain, cur)
		cur = e.Extends
	}
	for _, n := range slices.Backward(chain) {
		e := m.Environments[n]
		set := func(field string, dst *string, v string) {
			if v != "" {
				*dst = v
				sources[field] = "environments." + n
			}
		}
		set("target", &result.Target, e.Target)
		set("profile", &result.Profile, e.Profile)
		set("layout", &result.Layout, e.Layout)
		set("isolation", &result.Isolation, e.Isolation)
		set("prebuilt", &result.Prebuilt, e.Prebuilt)
		if e.Features != nil {
			result.Features = slices.Clone(e.Features)
			sources["features"] = "environments." + n
		}
		if e.NoDefaultFeatures != nil {
			v := *e.NoDefaultFeatures
			result.NoDefaultFeatures = &v
			sources["no-default-features"] = "environments." + n
		}
		for k, v := range e.Conditions {
			if result.Conditions == nil {
				result.Conditions = map[string]string{}
			}
			result.Conditions[k] = v
			sources["conditions."+k] = "environments." + n
		}
	}
	return result, sources, nil
}

// Include the build profile definition to detect changes that deliberately
// do not invalidate resolution. Keep the digest independent of absolute paths.
func (m *Manifest) EnvironmentDigest(name, profile string) (string, error) {
	e, _, err := m.Environment(name)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{e, m.Workspace.DefaultTarget, m.Profiles[profile]})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
