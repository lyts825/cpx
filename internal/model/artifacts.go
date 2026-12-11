package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
)

// PrebuiltArtifact pins one SDK archive and the platform variant it provides.
type PrebuiltArtifact struct {
	When               map[string]string `toml:"when,omitempty"`
	URLs               []string          `toml:"urls,omitempty" json:"-"`
	SHA256             string            `toml:"sha256"`
	TreeSHA256         string            `toml:"tree-sha256"`
	ReceiptSHA256      string            `toml:"receipt-sha256"`
	ReceiptProofSHA256 string            `toml:"receipt-proof-sha256,omitempty" json:",omitempty"`
	ABIContract        PrebuiltABI       `toml:"abi-contract"`
}

type PrebuiltABI struct {
	ABI        string `toml:"abi"`
	CXXRuntime string `toml:"cxx-runtime,omitempty"`
}

// VariantID identifies the selection rule independently of the receipt bytes.
func (a PrebuiltArtifact) VariantID() string {
	when := a.When
	if len(when) == 0 {
		when = nil
	}
	encoded, _ := json.Marshal(when)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// ValidatePrebuiltArtifactDraft checks an authored variant before publication
// computes any missing pins.
func ValidatePrebuiltArtifactDraft(a *PrebuiltArtifact) error {
	return validatePrebuiltArtifact(a, true)
}

func validatePrebuiltArtifact(a *PrebuiltArtifact, draft bool) error {
	if err := validateConditions(a.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if v := a.When["profile"]; v != "" && !ValidName(v) {
		return fmt.Errorf("invalid artifact profile %q", v)
	}
	for _, key := range []string{"linkage", "cxx-runtime"} {
		if v := a.When[key]; v != "" && v != "static" && v != "shared" {
			return fmt.Errorf("artifact %s must be static or shared", key)
		}
	}
	if err := validateSourceURLs("urls", a.URLs); err != nil {
		return err
	}
	for _, pin := range []struct {
		name  string
		value *string
	}{
		{"sha256", &a.SHA256}, {"tree-sha256", &a.TreeSHA256}, {"receipt-sha256", &a.ReceiptSHA256},
	} {
		if err := validateSourcePin(pin.name, pin.value, draft); err != nil {
			return err
		}
	}
	if err := validateSourcePin("receipt-proof-sha256", &a.ReceiptProofSHA256, true); err != nil {
		return err
	}
	switch a.ABIContract.ABI {
	case "c":
		if a.ABIContract.CXXRuntime != "" {
			return fmt.Errorf("a C abi-contract cannot specify cxx-runtime")
		}
	case "cxx", "c++":
		a.ABIContract.ABI = "c++"
		if !slices.Contains([]string{"static", "shared"}, a.ABIContract.CXXRuntime) {
			return fmt.Errorf("a C++ abi-contract requires cxx-runtime = static or shared")
		}
	default:
		return fmt.Errorf("abi-contract.abi must be c or c++")
	}
	return nil
}

func validatePrebuiltArtifacts(m *Manifest) error {
	if len(m.Artifacts) == 0 {
		return fmt.Errorf("build.driver = prebuilt requires at least one artifact")
	}
	seen := make(map[string]int, len(m.Artifacts))
	for i := range m.Artifacts {
		artifact := &m.Artifacts[i]
		if m.Build.Driver == "prebuilt" && (artifact.When["profile"] != "" || artifact.When["linkage"] != "" || artifact.When["cxx-runtime"] != "") {
			return fmt.Errorf("artifacts[%d]: build-time selectors require a native recipe", i)
		}
		if err := validatePrebuiltArtifact(artifact, false); err != nil {
			return fmt.Errorf("artifacts[%d]: %w", i, err)
		}
		key := artifact.VariantID()
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("artifacts[%d] duplicates the selection rule of artifacts[%d]", i, previous)
		}
		seen[key] = i
	}
	return nil
}

// SelectPrebuiltArtifact evaluates a package's platform and feature matrix.
func (m *Manifest) SelectPrebuiltArtifact(host, target string, conditions map[string]string, features []string) (*PrebuiltArtifact, error) {
	var selected *PrebuiltArtifact
	for i := range m.Artifacts {
		candidate := &m.Artifacts[i]
		if !MatchesFeatureConditions(candidate.When, host, target, conditions, features) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("PREBUILT_VARIANT_AMBIGUOUS: %s has multiple artifacts for host=%s target=%s features=%v", m.Port.Name, host, target, features)
		}
		selected = candidate
	}
	if selected == nil {
		return nil, fmt.Errorf("PREBUILT_VARIANT_MISSING: %s has no artifact for host=%s target=%s features=%v", m.Port.Name, host, target, features)
	}
	return selected, nil
}

func validatePrebuiltTarget(t Target, prebuilt bool) error {
	if !prebuilt {
		if t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "" || t.PrebuiltRuntimeFiles != nil {
			return fmt.Errorf("prebuilt file fields require build.driver = prebuilt")
		}
		return nil
	}
	if !LibraryTarget(t.Kind) {
		return fmt.Errorf("prebuilt driver requires a library target")
	}
	if t.Kind == "header-only" && (t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "") ||
		t.Kind == "staticlib" && t.PrebuiltImportLibrary != "" {
		return fmt.Errorf("prebuilt library and import library must match the target kind %q", t.Kind)
	}
	for _, file := range []string{t.PrebuiltLibrary, t.PrebuiltImportLibrary} {
		if file != "" {
			if err := validateSourcePath(file, false); err != nil {
				return err
			}
		}
	}
	seen := make(map[string]bool, len(t.PrebuiltRuntimeFiles))
	for _, file := range t.PrebuiltRuntimeFiles {
		if err := validateSourcePath(file, false); err != nil {
			return err
		}
		key := foldSourcePath(file)
		if seen[key] {
			return fmt.Errorf("duplicate prebuilt runtime file %q", file)
		}
		seen[key] = true
	}
	return nil
}

// MatchesPrebuiltFiles checks any explicit recipe paths against the SDK
// component. Runtime files are a set and the SDK determines their contents.
func (t Target) MatchesPrebuiltFiles(component PrebuiltComponent) bool {
	if t.PrebuiltLibrary != "" && t.PrebuiltLibrary != component.Library ||
		t.PrebuiltImportLibrary != "" && t.PrebuiltImportLibrary != component.ImportLibrary {
		return false
	}
	if t.PrebuiltRuntimeFiles == nil {
		return true
	}
	want, actual := slices.Clone(t.PrebuiltRuntimeFiles), slices.Clone(component.RuntimeFiles)
	slices.Sort(want)
	slices.Sort(actual)
	return slices.Equal(want, actual)
}
