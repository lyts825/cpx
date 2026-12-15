package envshim

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"cpx/internal/model"
)

// WorkspaceDigest covers the actual root and member declarations used by the
// compiler even when a user edits cpx.toml without regenerating the lock.
// Environment inheritance is tracked separately, so editing one unrelated
// profile or environment does not invalidate every other environment.
func WorkspaceDigest(root, profile string) (string, error) {
	m, err := model.LoadManifest(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return "", err
	}
	if len(pins.Entries) != 0 {
		data, err := pins.Encode()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:", model.ToolchainFile, len(data))
		h.Write(data)
	}
	for _, dir := range append([]string{"."}, m.Workspace.Members...) {
		item := m
		if dir != "." {
			item, err = model.LoadManifest(filepath.Join(root, filepath.FromSlash(dir)))
			if err != nil {
				return "", err
			}
		}
		item.Environments = nil
		item.Profiles = map[string]model.Profile{profile: item.Profiles[profile]}
		data, err := toml.Marshal(item)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:%s%d:", len(dir), dir, len(data))
		h.Write(data)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func lockMatches(file, expected string) bool {
	f, err := os.Open(file)
	if err != nil {
		return expected == "" && errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return fmt.Sprintf("%x", h.Sum(nil)) == expected
}

// A moved project environment can still be used as a read-only snapshot.
// If the project is present, never silently mix new declarations with old files.
func StaleReasons(root string, m Metadata) []string {
	var result []string
	lock := filepath.Join(root, "cpx-env.lock")
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		if _, err := os.Stat(filepath.Join(project, "cpx.toml")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		lock = filepath.Join(project, "cpx.lock")
		if m.Environment != "" {
			declaration, err := model.LoadManifest(project)
			if err != nil {
				return []string{"manifest-invalid"}
			}
			value, err := declaration.EnvironmentDigest(m.Environment, m.Profile)
			if err != nil || value != m.EnvironmentSHA256 {
				result = append(result, "environment-changed")
			}
		}
		if m.WorkspaceSHA256 != "" {
			value, err := WorkspaceDigest(project, m.Profile)
			if err != nil || value != m.WorkspaceSHA256 {
				result = append(result, "workspace-changed")
			}
		}
	}
	if !lockMatches(lock, m.LockSHA256) {
		result = append(result, "lock-changed")
	}
	return result
}

func RequireCurrent(root string, m Metadata) error {
	policy, err := model.LoadRevocations()
	if err != nil {
		return err
	}
	if len(policy) != 0 {
		index, err := LoadInstallation(root, m)
		if err != nil {
			return err
		}
		for _, component := range index.Components {
			if component.Origin == "" {
				return fmt.Errorf("ENV_STALE: 无法核验旧环境组件来源，请运行 cpx env repair --verify")
			}
			if err := policy.Check(component.Origin); err != nil {
				return err
			}
		}
	}
	if m.Generation == "" {
		return nil
	}
	if reasons := StaleReasons(root, m); len(reasons) != 0 {
		return fmt.Errorf("ENV_STALE: %s (%s)，请运行 cpx env repair --verify", root, strings.Join(reasons, ", "))
	}
	return nil
}
