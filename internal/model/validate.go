package model

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Masterminds/semver/v3"
)

var (
	identifier   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	macroName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reservedFile = regexp.MustCompile(`^(?i:aux|con|conin\$|conout\$|nul|prn|com[1-9¹²³]|lpt[1-9¹²³])$`)
)

func sortedKeys[M ~map[string]V, V any](m M) []string {
	return slices.Sorted(maps.Keys(m))
}

// ValidName reports whether a name is portable and safe to use in a package identity.
func ValidName(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	return identifier.MatchString(name) && !strings.HasSuffix(name, ".") && !reservedFile.MatchString(stem)
}

func validate(m *Manifest, port bool) error {
	if m.Format != 1 && (port || m.Format != 2) {
		return fmt.Errorf("unsupported format %d (projects support 1 and 2, ports support 1)", m.Format)
	}
	if m.Environments != nil && m.Format != 2 {
		return fmt.Errorf("[environments] requires project format = 2")
	}
	if err := m.validateEnvironments(); err != nil {
		return err
	}
	if port {
		if err := validatePort(m); err != nil {
			return err
		}
	} else if err := validateProject(m); err != nil {
		return err
	}
	if err := validateProfiles(m.Profiles); err != nil {
		return err
	}
	if err := validateDependencies("dependencies", m.Dependencies, port); err != nil {
		return err
	}
	if err := validateDependencies("dev-dependencies", m.DevDependencies, port); err != nil {
		return err
	}
	if err := validateDependencies("workspace.dependencies", m.Workspace.Dependencies, port); err != nil {
		return err
	}
	for _, name := range sortedKeys(m.DevDependencies) {
		for normal := range m.Dependencies {
			if strings.EqualFold(normal, name) {
				return fmt.Errorf("dev-dependencies.%s: dependency is already declared in dependencies", name)
			}
		}
	}
	if err := validateDependencies("build-dependencies", m.BuildDependencies, port); err != nil {
		return err
	}
	if err := validateDependencies("overrides", m.Overrides, port); err != nil {
		return err
	}
	for _, host := range sortedKeys(m.PairedDependencies) {
		target := m.PairedDependencies[host]
		if _, ok := m.BuildDependencies[host]; !ok {
			return fmt.Errorf("paired-dependencies.%s: %q is not a build dependency", host, host)
		}
		if _, ok := m.Dependencies[target]; !ok {
			return fmt.Errorf("paired-dependencies.%s: %q is not a target dependency", host, target)
		}
	}
	for i, conditions := range m.Supports {
		if len(conditions) == 0 {
			return fmt.Errorf("supports[%d]: at least one condition is required", i)
		}
		if err := validateConditions(conditions, false); err != nil {
			return fmt.Errorf("supports[%d]: %w", i, err)
		}
	}
	if err := validateFeatures(m); err != nil {
		return err
	}
	return validateTargets(m, port)
}

func validateProfiles(profiles map[string]Profile) error {
	for _, name := range sortedKeys(profiles) {
		if !ValidName(name) {
			return fmt.Errorf("invalid profile name %q", name)
		}
		if err := validateProfile(profiles[name]); err != nil {
			return fmt.Errorf("profiles.%s: %w", name, err)
		}
	}
	return nil
}

func validateProject(m *Manifest) error {
	if m.Project != nil && m.Project.BuildSystem != nil {
		switch *m.Project.BuildSystem {
		case BuildSystemCPX, BuildSystemCMakeNative, BuildSystemCMakeExternal:
		default:
			return fmt.Errorf("project.build-system %q is invalid (expected cpx, cmake-native or cmake-external)", *m.Project.BuildSystem)
		}
	}
	if m.Port != (Port{}) || m.Source.configured() || m.Build.Driver != "" || m.Artifacts != nil {
		return fmt.Errorf("port, source, build and artifacts sections are reserved for port.toml")
	}
	if err := ValidateRegistryRoutes(m.Registries, m.Mirrors); err != nil {
		return err
	}
	if !m.Package.declared() {
		if len(m.Workspace.Members) == 0 || len(m.Targets) != 0 {
			return fmt.Errorf("package is required for a project with targets or without workspace members")
		}
		if len(m.DevDependencies) != 0 {
			return fmt.Errorf("dev-dependencies requires a named package")
		}
	} else {
		if err := validatePackageID("package", m.Package.Name, m.Package.Version); err != nil {
			return err
		}
		if m.Package.Edition != "" && CXXLevel(m.Package.Edition) == 0 {
			return fmt.Errorf("package.edition %q is unsupported", m.Package.Edition)
		}
		switch m.Package.ABI {
		case "", "c", "c++", "cxx":
		default:
			return fmt.Errorf("package.abi %q is unsupported (expected c or c++)", m.Package.ABI)
		}
		if err := validatePublicationMetadata("package", m.Package.License, m.Package.LicenseFile, m.Package.Description, m.Package.Repository); err != nil {
			return err
		}
		if err := validatePaths("package.include", m.Package.Include, true); err != nil {
			return err
		}
		if err := validatePaths("package.exclude", m.Package.Exclude, true); err != nil {
			return err
		}
	}
	if err := validateWorkspacePatches(m.Patches); err != nil {
		return err
	}
	return validateWorkspace(m.Workspace)
}

func validatePort(m *Manifest) error {
	if m.Project != nil {
		return fmt.Errorf("project section is reserved for cpx.toml")
	}
	if m.Package.declared() || m.Workspace.Members != nil || m.Workspace.ResolveTargets != nil ||
		m.Workspace.DefaultTarget != "" || m.Workspace.Dependencies != nil || m.DevDependencies != nil ||
		m.Profiles != nil || m.Overrides != nil || m.Patches != nil || m.Registries != nil || m.Mirrors != nil {
		return fmt.Errorf("package, workspace, profiles, overrides, patches, registries and mirrors sections are reserved for cpx.toml")
	}
	if err := validatePackageID("port", m.Port.Name, m.Port.Version); err != nil {
		return err
	}
	if err := validatePublicationMetadata("port", m.Port.License, m.Port.LicenseFile, m.Port.Description, m.Port.Repository); err != nil {
		return err
	}
	if m.Port.Revision < 1 {
		return fmt.Errorf("port.revision must be a positive integer")
	}
	if m.Port.Edition != "" && CXXLevel(m.Port.Edition) == 0 {
		return fmt.Errorf("port.edition %q is unsupported", m.Port.Edition)
	}
	switch m.Port.ABI {
	case "", "c", "c++", "cxx":
	default:
		return fmt.Errorf("port.abi %q is unsupported (expected c or c++)", m.Port.ABI)
	}
	switch m.Build.Driver {
	case "native":
		if m.Artifacts != nil {
			if err := validatePrebuiltArtifacts(m); err != nil {
				return err
			}
		}
	case "header-only":
		if m.Artifacts != nil {
			return fmt.Errorf("artifacts require a native or prebuilt build driver")
		}
	case "prebuilt":
		if err := validatePrebuiltArtifacts(m); err != nil {
			return err
		}
		if len(m.Source.Patches) != 0 || m.Source.PatchedTreeSHA256 != "" {
			return fmt.Errorf("prebuilt artifacts cannot be changed by source patches")
		}
	default:
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: build.driver %q is unsupported (expected native, header-only or prebuilt)", m.Build.Driver)
	}
	if m.Build.Driver != "prebuilt" || m.Source.configured() {
		if err := validateSource(&m.Source, false); err != nil {
			return err
		}
	}
	if len(m.Targets) == 0 {
		return fmt.Errorf("port must declare at least one target")
	}
	return nil
}

func (p Package) declared() bool {
	return p.Name != "" || p.Version != "" || p.Edition != "" || p.ABI != "" ||
		p.License != "" || p.LicenseFile != "" || p.Description != "" || p.Repository != "" ||
		p.Include != nil || p.Exclude != nil
}

func validatePublicationMetadata(field, license, licenseFile, description, repository string) error {
	if strings.ContainsFunc(license, unicode.IsControl) || strings.ContainsFunc(description, unicode.IsControl) {
		return fmt.Errorf("%s.description and %s.license cannot contain control characters", field, field)
	}
	if licenseFile != "" {
		if err := validatePath(licenseFile, false, false); err != nil {
			return fmt.Errorf("%s.license-file: %w", field, err)
		}
		if licenseFile == "." || path.Clean(licenseFile) != licenseFile {
			return fmt.Errorf("%s.license-file must name a package-relative file", field)
		}
	}
	if repository != "" {
		if err := ValidateSourceURL(repository); err != nil {
			return fmt.Errorf("%s.repository: %w", field, err)
		}
	}
	return nil
}

func validatePackageID(field, name, version string) error {
	if !ValidName(name) {
		return fmt.Errorf("%s.name %q is invalid", field, name)
	}
	if _, err := semver.StrictNewVersion(version); err != nil {
		return fmt.Errorf("%s.version %q must be a semantic version: %w", field, version, err)
	}
	return nil
}

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validateWorkspace(w Workspace) error {
	membersSeen := make(map[string]string)
	for i, member := range w.Members {
		if err := validatePath(member, false, false); err != nil || path.Clean(member) == "." {
			return fmt.Errorf("workspace.members[%d]: invalid workspace subdirectory %q", i, member)
		}
		key := strings.ToLower(path.Clean(member))
		if previous, ok := membersSeen[key]; ok {
			return fmt.Errorf("workspace.members[%d]: %q duplicates %q", i, member, previous)
		}
		membersSeen[key] = member
	}
	if w.DefaultTarget != "" && !SupportedTarget(w.DefaultTarget) {
		return fmt.Errorf("TARGET_UNSUPPORTED: workspace.default-target %q", w.DefaultTarget)
	}
	rowsSeen := make(map[string]int)
	for i, row := range w.ResolveTargets {
		if !SupportedTarget(row.Target) {
			return fmt.Errorf("TARGET_UNSUPPORTED: workspace.resolve-targets[%d].target %q", i, row.Target)
		}
		if row.Target == WASITarget && row.Host != WindowsTarget && row.Host != LinuxTarget {
			return fmt.Errorf("TARGET_UNSUPPORTED: workspace.resolve-targets[%d] requires an explicit Windows or Linux host for %s", i, WASITarget)
		}
		if row.Host == "" {
			row.Host = DefaultHostForTarget(row.Target)
		}
		if !SupportedTarget(row.Host) || row.Host == WASITarget {
			return fmt.Errorf("TARGET_UNSUPPORTED: workspace.resolve-targets[%d].host %q", i, row.Host)
		}
		if err := validateNames(row.RootFeatures); err != nil {
			return fmt.Errorf("workspace.resolve-targets[%d].root-features: %w", i, err)
		}
		if err := ValidateMatrixConditions(row.Conditions); err != nil {
			return fmt.Errorf("workspace.resolve-targets[%d].conditions: %w", i, err)
		}
		row.RootFeatures = slices.Clone(row.RootFeatures)
		slices.Sort(row.RootFeatures)
		if len(row.Conditions) == 0 {
			row.Conditions = nil
		}
		key, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if previous, ok := rowsSeen[string(key)]; ok {
			return fmt.Errorf("workspace.resolve-targets[%d] duplicates row %d", i, previous)
		}
		rowsSeen[string(key)] = i
	}
	return nil
}

// ValidateMatrixConditions checks custom values shared by TOML and CLI matrix selectors.
func ValidateMatrixConditions(conditions map[string]string) error {
	return validateConditions(conditions, true)
}

// ValidateWhen validates a dependency predicate, including platform selectors.
func ValidateWhen(conditions map[string]string) error {
	return validateConditions(conditions, false)
}

func validateConditions(conditions map[string]string, matrix bool) error {
	for _, key := range sortedKeys(conditions) {
		value := conditions[key]
		if !ValidName(key) || value == "" || strings.TrimSpace(value) != value || strings.ContainsFunc(value, unicode.IsControl) {
			return fmt.Errorf("invalid condition %q = %q", key, value)
		}
		if matrix && slices.Contains([]string{"arch", "host", "os", "target"}, key) {
			return fmt.Errorf("condition %q is reserved", key)
		}
		switch key {
		case "arch":
			if value != "x86_64" && value != "wasm32" {
				return fmt.Errorf("unsupported architecture condition %q", value)
			}
		case "host", "target":
			if !SupportedTarget(value) || key == "host" && value == WASITarget {
				return fmt.Errorf("TARGET_UNSUPPORTED: %s condition %q", key, value)
			}
		case "os":
			if value != "windows" && value != "linux" && value != "wasi" {
				return fmt.Errorf("unsupported OS condition %q", value)
			}
		}
	}
	return nil
}

func validateNames(names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !ValidName(name) {
			return fmt.Errorf("invalid name %q", name)
		}
		if seen[name] {
			return fmt.Errorf("duplicate name %q", name)
		}
		seen[name] = true
	}
	return nil
}

func validatePath(p string, glob, allowParent bool) error {
	if p == "" || path.IsAbs(p) || strings.ContainsAny(p, `\:<>"|`) || strings.ContainsFunc(p, unicode.IsControl) {
		return fmt.Errorf("expected a portable relative path, got %q", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == "." {
			continue
		}
		if part == ".." && allowParent {
			continue
		}
		stem, _, _ := strings.Cut(part, ".")
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || reservedFile.MatchString(strings.TrimRight(stem, " ")) {
			return fmt.Errorf("invalid component %q in %q", part, p)
		}
		if !glob && strings.ContainsAny(part, "*?") {
			return fmt.Errorf("expected a literal path, got %q", p)
		}
		if glob && strings.ContainsAny(part, "*?[") {
			if _, err := path.Match(part, ""); err != nil {
				return fmt.Errorf("invalid source glob %q: %w", p, err)
			}
		}
	}
	return nil
}
