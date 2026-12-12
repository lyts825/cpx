package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
)

type environmentSelection struct {
	Name     string            `json:"name"`
	Source   string            `json:"source"`
	Settings model.Environment `json:"settings"`
	Origins  map[string]string `json:"origins"`
	Digest   string            `json:"declaration_sha256"`
}

func projectEnv(root, name string) string {
	if name != "" && name != "default" {
		return filepath.Join(root, ".cpx", "envs", name)
	}
	return defaultEnv(root)
}

func (o options) selectedEnv(root string) string {
	if o.selection != nil {
		return projectEnv(root, o.selection.Name)
	}
	return defaultEnv(root)
}

func preferencePath(root string) string { return filepath.Join(root, ".cpx", "selected-env") }

func useEnvironment(o options, out io.Writer) error {
	if len(o.positional) != 1 || !model.ValidEnvironmentName(o.positional[0]) {
		return usageError("用法 cpx env use <名称>")
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	o.values["env-name"] = o.positional[0]
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	if err := platform.WriteFile(preferencePath(root), []byte(o.selection.Name+"\n"), 0644); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, o.selection)
	}
	_, err = fmt.Fprintf(out, "本机交互默认环境 %s  %s / %s\n", o.selection.Name, o.selection.Settings.Target, o.selection.Settings.Profile)
	return err
}

func (o *options) selectEnvironment(root string) error {
	n := o.values["env-name"]
	if root == "" {
		if n != "" {
			return usageError("--env-name 需要包含 cpx.toml 的工作区")
		}
		return nil
	}
	m, err := model.LoadManifest(root)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	explicit := n != ""
	source := "command"
	if !explicit {
		n, source = "default", "default"
		if os.Getenv("CI") == "" && o.values["frozen"] == "" && isTerminalWriter(os.Stdin) {
			data, err := os.ReadFile(preferencePath(root))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil {
				n, source = strings.TrimSpace(string(data)), "local"
				if !model.ValidEnvironmentName(n) {
					return fmt.Errorf("ENV_MISMATCH: 本机环境偏好无效，请运行 cpx env use default")
				}
			}
		}
	}
	e, origins, err := m.Environment(n)
	if err != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %w", err)
	}
	if e.Target == "" && m.Workspace.DefaultTarget != "" {
		e.Target = m.Workspace.DefaultTarget
		origins["target"] = "workspace.default-target"
	}
	layout := "flat"
	if m.Format == 2 {
		layout = "isolated"
	}
	for _, field := range []struct {
		k        string
		at       *string
		fallback string
	}{
		{"target", &e.Target, model.HostTarget()}, {"profile", &e.Profile, "debug"},
		{"layout", &e.Layout, layout}, {"isolation", &e.Isolation, "strict"}, {"prebuilt", &e.Prebuilt, "auto"},
	} {
		value := o.values[field.k]
		switch {
		case value != "":
			if explicit && (field.k == "target" || field.k == "profile") && *field.at != "" && value != *field.at {
				return usageError("--%s %s 与环境 %s 声明的 %s 冲突", field.k, value, n, *field.at)
			}
			*field.at = value
			origins[field.k] = "command"
		case *field.at != "":
			o.values[field.k] = *field.at
		default:
			*field.at = field.fallback
			origins[field.k] = "builtin"
			if field.k == "layout" && m.Format == 2 {
				o.values[field.k] = layout
			}
		}
	}
	if o.features != nil || o.values["all-features"] != "" {
		e.Features = slices.Clone(o.features)
		origins["features"] = "command"
	} else {
		o.features = slices.Clone(e.Features)
	}
	if o.values["no-default-features"] != "" {
		v := true
		e.NoDefaultFeatures = &v
		origins["no-default-features"] = "command"
	} else if e.NoDefaultFeatures != nil && *e.NoDefaultFeatures {
		o.values["no-default-features"] = "true"
	}
	for k, v := range o.conditions {
		if e.Conditions == nil {
			e.Conditions = map[string]string{}
		}
		e.Conditions[k] = v
		origins["conditions."+k] = "command"
	}
	o.conditions = e.Conditions
	digest, err := m.EnvironmentDigest(n, e.Profile)
	if err != nil {
		return err
	}
	o.selection = &environmentSelection{Name: n, Source: source, Settings: e, Origins: origins, Digest: digest}
	return nil
}

func (s *environmentSelection) record(m *envshim.Metadata) {
	if s == nil || m.Kind != "project" {
		return
	}
	m.Environment = s.Name
	m.EnvironmentSHA256 = s.Digest
	m.Origins = s.Origins
}

// Explicit creation overrides are retained when only the lock changed.
// Reload declarations on repair if the effective environment was edited.
func refreshDeclaration(root string, m *envshim.Metadata) error {
	if m.Environment == "" {
		return nil
	}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	digest, err := manifest.EnvironmentDigest(m.Environment, m.Profile)
	if err != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %w", err)
	}
	if digest == m.EnvironmentSHA256 {
		return nil
	}
	o := options{values: map[string]string{"env-name": m.Environment}}
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	s := o.selection
	m.Target, m.Profile = s.Settings.Target, s.Settings.Profile
	m.Prebuilt, m.Layout, m.Isolation = s.Settings.Prebuilt, s.Settings.Layout, s.Settings.Isolation
	m.Features, m.FeaturesSelected = cloneFeatures(o.features), o.features != nil
	m.AllFeatures, m.NoDefaultFeatures = false, o.values["no-default-features"] != ""
	m.Conditions = o.conditions
	if m.AutoPrompt {
		m.Prompt = cmp.Or(m.Member, filepath.Base(root)) + "/" + m.Profile
	}
	s.record(m)
	return nil
}
