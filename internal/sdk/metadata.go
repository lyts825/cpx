// Package sdk authenticates and opens relocatable cpx installation prefixes.
package sdk

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"github.com/Masterminds/semver/v3"
)

const (
	OwnerPath        = ".cpx-install.json"
	InstallPath      = "share/cpx/install.json"
	BuildReceiptPath = "share/cpx/build-receipt.json"
)

type ownerRecord struct {
	Format int         `json:"format"`
	Files  []ownerFile `json:"files"`
}

type ownerFile struct {
	Path   string      `json:"path"`
	SHA256 string      `json:"sha256"`
	Mode   fs.FileMode `json:"mode"`
}

type installRecord struct {
	Format         int                `json:"format"`
	Target         string             `json:"target"`
	Profile        string             `json:"profile"`
	Toolchain      string             `json:"toolchain"`
	CompilerTarget string             `json:"compiler_target,omitempty"`
	Components     []installComponent `json:"components"`
}

type installComponent struct {
	BinaryABI             *model.BinaryABI       `json:"binary_abi,omitempty"`
	Export                *model.TargetExport    `json:"export,omitempty"`
	Package               string                 `json:"package"`
	Version               string                 `json:"version"`
	ABI                   string                 `json:"abi,omitempty"`
	Revision              int                    `json:"revision,omitempty"`
	Features              []string               `json:"features,omitempty"`
	Runtime               string                 `json:"cxx_runtime,omitempty"`
	RuntimeFiles          []string               `json:"runtime_files,omitempty"`
	Licenses              []string               `json:"licenses,omitempty"`
	DefaultExport         *bool                  `json:"default_export,omitempty"`
	ProfileSettingsSHA256 string                 `json:"profile_settings_sha256,omitempty"`
	Modules               []model.PrebuiltModule `json:"modules,omitempty"`
	Options               installOptions         `json:"compiler_options"`
	Interface             installInterface       `json:"interface"`
}

type installInterface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []model.PrebuiltDependency
	CXX, CABI                             bool
	CXXStandard                           int
	// Older Windows and Linux format 1 exporters always wrote this key as null.
	// Keep the reader strict without emitting the obsolete member in new SDKs.
	LegacyPlaceholder *struct{} `json:"Frameworks,omitempty"`
}

type installOptions struct {
	CStandard        string   `json:"c_standard,omitempty"`
	CXXStandard      string   `json:"cxx_standard,omitempty"`
	DebugInfo        string   `json:"debug_info,omitempty"`
	Optimization     string   `json:"optimization,omitempty"`
	CPU              string   `json:"cpu,omitempty"`
	Exceptions       *bool    `json:"exceptions,omitempty"`
	RTTI             *bool    `json:"rtti,omitempty"`
	Warnings         string   `json:"warnings,omitempty"`
	WarningsAsErrors *bool    `json:"warnings_as_errors,omitempty"`
	Visibility       string   `json:"visibility,omitempty"`
	Assertions       *bool    `json:"assertions,omitempty"`
	Sanitize         []string `json:"sanitize,omitempty"`
	LTO              string   `json:"lto,omitempty"`
	Strip            string   `json:"strip,omitempty"`
	GCSections       *bool    `json:"gc_sections,omitempty"`
}

type buildReceipt struct {
	Format         int                `json:"format"`
	InstallSHA256  string             `json:"install_sha256"`
	Target         string             `json:"target"`
	Profile        string             `json:"profile"`
	Toolchain      string             `json:"toolchain"`
	CompilerTarget string             `json:"compiler_target,omitempty"`
	Actions        []receiptAction    `json:"actions"`
	Generated      []generatedHeader  `json:"generated_headers,omitempty"`
	Prebuilt       []prebuiltEvidence `json:"prebuilt_components,omitempty"`
}

type prebuiltEvidence struct {
	Component string `json:"component"`
	SHA256    string `json:"sha256"`
}

type receiptAction struct {
	Component   string           `json:"component"`
	Kind        string           `json:"kind"`
	ToolID      string           `json:"tool_id"`
	Directory   string           `json:"directory"`
	Arguments   []string         `json:"arguments"`
	Environment []string         `json:"environment,omitempty"`
	Features    []string         `json:"features,omitempty"`
	Settings    []receiptSetting `json:"settings,omitempty"`
	Inputs      []receiptInput   `json:"inputs,omitempty"`
	SearchRoots []string         `json:"search_roots,omitempty"`
	Outputs     []string         `json:"outputs,omitempty"`
}

type receiptSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type receiptInput struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type receiptProbe struct {
	Macro string `json:"macro"`
	Value string `json:"value"`
	Style string `json:"style,omitempty"`
}

type generatedHeader struct {
	Component   string         `json:"component"`
	Path        string         `json:"path"`
	InstallPath string         `json:"install_path,omitempty"`
	SHA256      string         `json:"sha256"`
	Public      bool           `json:"public"`
	Probes      []receiptProbe `json:"probes,omitempty"`
	Template    string         `json:"template,omitempty"`
	TemplateSHA string         `json:"template_sha256,omitempty"`
}

func projectInstall(pkg *model.PrebuiltPackage, dirs map[string]bool, install installRecord, receipt *buildReceipt) error {
	if install.Format != 1 || len(install.Components) == 0 || !model.SupportedTarget(install.Target) ||
		!model.ValidName(install.Profile) || install.Toolchain == "" {
		return fmt.Errorf("invalid SDK installation identity")
	}
	if receipt != nil && (receipt.Format != 1 || receipt.InstallSHA256 != pkg.Files[InstallPath].SHA256 ||
		receipt.Target != install.Target || receipt.Profile != install.Profile || receipt.Toolchain != install.Toolchain ||
		receipt.CompilerTarget != install.CompilerTarget) {
		return fmt.Errorf("SDK build receipt does not authenticate the installation manifest and target")
	}
	pkg.Target, pkg.Profile, pkg.Toolchain, pkg.CompilerTarget = install.Target, install.Profile, install.Toolchain, install.CompilerTarget
	pkg.Components = make(map[string]model.PrebuiltComponent, len(install.Components))
	packageID := make(map[string]installComponent)
	names := make(map[string]bool)
	for _, item := range install.Components {
		iface := item.Interface
		id := item.Package + "/" + iface.Name
		folded := strings.ToLower(id)
		_, versionErr := semver.StrictNewVersion(item.Version)
		if !model.ValidName(item.Package) || !model.ValidName(iface.Name) || versionErr != nil ||
			item.Revision < 0 || names[folded] || item.ABI != "" && item.ABI != "c" && item.ABI != "c++" && item.ABI != "cxx" {
			return fmt.Errorf("invalid SDK component %q", id)
		}
		if item.ProfileSettingsSHA256 != "" && !digestValid(item.ProfileSettingsSHA256) {
			return fmt.Errorf("invalid SDK profile settings digest on %q", id)
		}
		names[folded] = true
		if prior, ok := packageID[strings.ToLower(item.Package)]; ok && (prior.Package != item.Package ||
			prior.Version != item.Version || prior.Revision != item.Revision || prior.ABI != item.ABI) {
			return fmt.Errorf("inconsistent SDK package identity %q", item.Package)
		}
		packageID[strings.ToLower(item.Package)] = item
		if err := validateInterface(pkg, dirs, item); err != nil {
			return fmt.Errorf("SDK component %s: %w", id, err)
		}
		if err := model.ValidateTargetExport(item.Export); err != nil {
			return fmt.Errorf("SDK component %q: %w", id, err)
		}
		if abi := item.BinaryABI; abi != nil {
			if install.Target == model.MSVCTarget && !slices.Contains([]string{"MT", "MD", "MDd"}, abi.CRT) || install.Target != model.MSVCTarget && abi.CRT != "" {
				return fmt.Errorf("invalid CRT on SDK component %q", id)
			}
			if iface.Kind == "header-only" || abi.Target != install.Target || abi.Toolchain != install.Toolchain ||
				abi.Runtime != item.Runtime || abi.CABI != iface.CABI || abi.Linkage+"lib" != iface.Kind {
				return fmt.Errorf("inconsistent binary ABI on SDK component %q", id)
			}
		}
		pkg.Components[id] = model.PrebuiltComponent{
			BinaryABI: item.BinaryABI,
			Export:    item.Export,
			Package:   item.Package, Name: iface.Name, Version: item.Version, ABI: item.ABI, Kind: iface.Kind,
			Revision: item.Revision, CXXStandard: iface.CXXStandard, CXX: iface.CXX, CABI: iface.CABI,
			Library: iface.Library, ImportLibrary: iface.ImportLibrary, Runtime: item.Runtime,
			Includes: iface.IncludeDirs, Defines: iface.Defines, SystemLibraries: iface.SystemLibraries,
			RuntimeFiles: item.RuntimeFiles, Licenses: item.Licenses, Features: item.Features, Public: iface.Public, Private: iface.Private,
			DefaultExport:         item.DefaultExport,
			Modules:               item.Modules,
			ProfileSettingsSHA256: item.ProfileSettingsSHA256,
			Options: model.PrebuiltOptions{CStandard: item.Options.CStandard, CXXStandard: item.Options.CXXStandard,
				CPU: item.Options.CPU, LTO: item.Options.LTO, Exceptions: item.Options.Exceptions, RTTI: item.Options.RTTI,
				Assertions: item.Options.Assertions, Sanitize: item.Options.Sanitize},
		}
	}
	active, complete := make(map[string]bool), make(map[string]bool)
	var verifyComponent func(id string) error
	verifyComponent = func(id string) error {
		if active[id] {
			return fmt.Errorf("SDK component dependency cycle at %q", id)
		}
		if complete[id] {
			return nil
		}
		active[id] = true
		item := pkg.Components[id]
		for _, list := range [][]model.PrebuiltDependency{item.Public, item.Private} {
			for _, dep := range list {
				targetID := dep.Package + "/" + dep.Target
				target, ok := pkg.Components[targetID]
				if !ok || dep.WholeArchive && target.Kind != "staticlib" && target.Kind != "lib" {
					return fmt.Errorf("invalid SDK component dependency %q -> %s/%s", id, dep.Package, dep.Target)
				}
				if err := verifyComponent(targetID); err != nil {
					return err
				}
			}
		}
		delete(active, id)
		complete[id] = true
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(pkg.Components)) {
		if err := verifyComponent(id); err != nil {
			return err
		}
	}
	if receipt == nil {
		return nil
	}
	for _, action := range receipt.Actions {
		if _, ok := pkg.Components[action.Component]; !ok || action.Kind == "" || action.ToolID == "" {
			return fmt.Errorf("invalid SDK build action for %q", action.Component)
		}
	}
	for _, evidence := range receipt.Prebuilt {
		if _, ok := pkg.Components[evidence.Component]; !ok || !digestValid(evidence.SHA256) {
			return fmt.Errorf("invalid prebuilt SDK evidence for %q", evidence.Component)
		}
	}
	for _, header := range receipt.Generated {
		if _, ok := pkg.Components[header.Component]; !ok || !digestValid(header.SHA256) ||
			header.Public && pkg.Files[header.InstallPath].SHA256 != header.SHA256 {
			return fmt.Errorf("invalid generated header receipt for %q", header.Component)
		}
	}
	return nil
}

var macroName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
var moduleName = regexp.MustCompile(`^[\pL_][\pL\pM\p{Nd}_]*(\.[\pL_][\pL\pM\p{Nd}_]*)*(:[\pL_][\pL\pM\p{Nd}_]*(\.[\pL_][\pL\pM\p{Nd}_]*)*)?$`)

func validateInterface(pkg *model.PrebuiltPackage, dirs map[string]bool, item installComponent) error {
	iface := item.Interface
	if iface.LegacyPlaceholder != nil {
		return fmt.Errorf("unexpected non-null reserved SDK interface field")
	}
	switch iface.Kind {
	case "header-only":
		if iface.Library != "" || iface.ImportLibrary != "" {
			return fmt.Errorf("header-only component names a binary")
		}
	case "staticlib", "lib", "sharedlib":
		if !strings.HasPrefix(iface.Library, "lib/") && !strings.HasPrefix(iface.Library, "bin/") {
			return fmt.Errorf("component binary must be beneath lib/ or bin/")
		}
	default:
		return fmt.Errorf("unsupported library kind %q", iface.Kind)
	}
	if iface.ImportLibrary != "" && (iface.Kind != "sharedlib" || model.OSForTarget(pkg.Target) != "windows" ||
		!strings.HasPrefix(iface.ImportLibrary, "lib/")) {
		return fmt.Errorf("unexpected import library")
	}
	for _, file := range []string{iface.Library, iface.ImportLibrary} {
		if file != "" && pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned binary %q", file)
		}
	}
	for _, dir := range iface.IncludeDirs {
		if !strings.HasPrefix(dir, "include/") || !dirs[dir] {
			return fmt.Errorf("unowned include directory %q", dir)
		}
	}
	for _, file := range item.RuntimeFiles {
		if !(strings.HasPrefix(file, "lib/") || strings.HasPrefix(file, "bin/")) || pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned runtime file %q", file)
		}
	}
	for _, file := range item.Licenses {
		if !strings.HasPrefix(file, "share/licenses/") || pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned license file %q", file)
		}
	}
	for _, define := range iface.Defines {
		name, value, _ := strings.Cut(define, "=")
		if !macroName.MatchString(name) || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("invalid SDK compile definition %q", define)
		}
	}
	for _, name := range iface.SystemLibraries {
		value, ok := platform.ParseSystemLibrary(name)
		if !ok || value != name {
			return fmt.Errorf("invalid SDK system interface name %q", name)
		}
	}
	modules := make(map[string]bool)
	for _, module := range item.Modules {
		extension := strings.ToLower(path.Ext(module.Source))
		if iface.Kind == "header-only" || !moduleName.MatchString(module.Name) || modules[module.Name] ||
			module.Public && strings.Contains(module.Name, ":") ||
			extension != ".cppm" && extension != ".ixx" && extension != ".mpp" ||
			!digestValid(module.SHA256) || pkg.Files[module.Source].SHA256 != module.SHA256 {
			return fmt.Errorf("invalid SDK module %q at %q", module.Name, module.Source)
		}
		modules[module.Name] = true
	}
	return nil
}
