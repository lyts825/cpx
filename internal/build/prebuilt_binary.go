package build

import (
	"bytes"
	"cmp"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/bininspect"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

type prebuiltImage struct {
	name, file string
	image      bininspect.Image
}

func validatePrebuiltPlan(ctx context.Context, tools *toolchain.Tools, plan *plan) error {
	for _, unit := range plan.units {
		if sdk := unit.prebuilt; sdk != nil {
			if err := checkPrebuiltPlatform(sdk.sdk, tools, plan.profile, sdk.component.BinaryABI != nil); err != nil {
				return err
			}
			if err := checkComponentABI(unit, plan, tools); err != nil {
				return err
			}
			if err := checkPrebuiltConfiguration(unit, plan); err != nil {
				return err
			}
			if err := sdk.verifyIncludes(ctx); err != nil {
				return err
			}
			files, err := inspectPrebuiltComponent(ctx, tools.Target, sdk)
			if err != nil {
				return err
			}
			if err := verifyPrebuiltRuntimeClosure(tools, plan, unit.linkInputs(), files); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyPrebuiltRuntimeClosure(tools *toolchain.Tools, plan *plan, dependencies []*unit, images []prebuiltImage) error {
	if len(images) == 0 {
		return nil
	}
	providers := make(map[string]bool)
	for _, unit := range dependencies {
		if unit.kind == "sharedlib" {
			name, _ := outputNames(tools.Target, unit)
			providers[prebuiltRuntimeKey(tools.Target, filepath.Base(name))] = true
		}
		if unit.prebuilt != nil {
			for _, runtime := range unit.prebuilt.component.RuntimeFiles {
				providers[prebuiltRuntimeKey(tools.Target, path.Base(runtime))] = true
			}
		}
	}
	for _, runtime := range images {
		providers[prebuiltRuntimeKey(tools.Target, runtime.name)] = true
	}
	if plan.runtimeLibrary != "" {
		providers[prebuiltRuntimeKey(tools.Target, filepath.Base(plan.runtimeLibrary))] = true
	}
	for _, runtime := range images {
		if err := bininspect.ValidateBaseline(tools.Target, tools.CompilerTarget, runtime.file, runtime.image); err != nil {
			return fmt.Errorf("PREBUILT_INCOMPATIBLE: %w", err)
		}
		for _, name := range runtime.image.Imports {
			if bininspect.SystemImport(tools.Target, name) {
				continue
			}
			leaf := name
			if tools.Target == platform.MacOSTarget {
				leaf = strings.TrimPrefix(leaf, "@rpath/")
			}
			if leaf != path.Base(leaf) || strings.ContainsAny(leaf, `\:`) ||
				!providers[prebuiltRuntimeKey(tools.Target, leaf)] {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK image %s imports undeclared runtime %q", runtime.name, name)
			}
		}
	}
	return nil
}

func componentABI(u *unit, p *plan, tools *toolchain.Tools) *model.BinaryABI {
	if u.kind == "header-only" {
		return nil
	}
	abi := &model.BinaryABI{Target: tools.Target, Toolchain: tools.ID,
		Linkage: strings.TrimSuffix(u.kind, "lib"), CABI: u.cABIBoundary(), CRT: p.profile.CRT,
		Sanitize: slices.Clone(p.profile.Sanitize)}
	slices.Sort(abi.Sanitize)
	abi.Sanitize = slices.Compact(abi.Sanitize)
	if u.kind == "sharedlib" {
		abi.Runtime = p.runtime
	}
	if u.cABIBoundary() {
		abi.Runtime = "c-only"
	}
	if u.cxx && !u.cABIBoundary() {
		abi.Runtime = p.runtime
		abi.Exceptions, abi.RTTI = prebuiltBool(u.exceptions, true), prebuiltBool(u.rtti, true)
		abi.CXXStandard = cmp.Or(u.standard, p.profile.CXXStandard)
		_, defines := u.compileInterface()
		for _, define := range defines {
			name, value, ok := strings.Cut(define, "=")
			switch name {
			case "_GLIBCXX_USE_CXX11_ABI", "_GLIBCXX_DEBUG", "_GLIBCXX_DEBUG_PEDANTIC",
				"_LIBCPP_ABI_VERSION", "_LIBCPP_ABI_UNSTABLE", "_LIBCPP_ABI_NAMESPACE",
				"_LIBCPP_HARDENING_MODE", "_ITERATOR_DEBUG_LEVEL", "_HAS_ITERATOR_DEBUGGING", "_SECURE_SCL":
				if abi.STLMacros == nil {
					abi.STLMacros = make(map[string]string)
				}
				if !ok {
					value = "1"
				}
				abi.STLMacros[name] = value
			}
		}
	}
	return abi
}

func checkComponentABI(u *unit, p *plan, tools *toolchain.Tools) error {
	got := u.prebuilt.component.BinaryABI
	if got == nil {
		return nil
	}
	wanted := componentABI(u, p, tools)
	if wanted == nil {
		return prebuiltIncompatible(u.key, "binary ABI", nil, got.Linkage)
	}
	for _, f := range []struct{ name, want, have string }{
		{"target", wanted.Target, got.Target},
		{"toolchain ABI", wanted.Toolchain, got.Toolchain},
		{"linkage", wanted.Linkage, got.Linkage},
		{"C++ runtime", wanted.Runtime, got.Runtime},
		{"C++ standard", wanted.CXXStandard, got.CXXStandard},
		{"CRT", wanted.CRT, got.CRT},
	} {
		if f.want != f.have {
			return prebuiltIncompatible(u.key, f.name, f.want, f.have)
		}
	}
	for _, f := range []struct {
		name       string
		want, have bool
	}{
		{"C ABI boundary", wanted.CABI, got.CABI},
		{"exceptions", wanted.Exceptions, got.Exceptions},
		{"RTTI", wanted.RTTI, got.RTTI},
	} {
		if f.want != f.have {
			return prebuiltIncompatible(u.key, f.name, f.want, f.have)
		}
	}
	if !slices.Equal(wanted.Sanitize, got.Sanitize) {
		return prebuiltIncompatible(u.key, "sanitizers", wanted.Sanitize, got.Sanitize)
	}
	for _, macros := range []map[string]string{wanted.STLMacros, got.STLMacros} {
		for _, name := range slices.Sorted(maps.Keys(macros)) {
			a, aOK := wanted.STLMacros[name]
			b, bOK := got.STLMacros[name]
			if aOK != bOK || a != b {
				if !aOK {
					a = "(unset)"
				}
				if !bOK {
					b = "(unset)"
				}
				return prebuiltIncompatible(u.key, name, a, b)
			}
		}
	}
	return nil
}

func checkPrebuiltConfiguration(u *unit, p *plan) error {
	component := u.prebuilt.component
	if settings := component.ProfileSettingsSHA256; settings != "" && component.BinaryABI == nil {
		if expected := prebuiltProfileDigest(p.profile); expected != settings {
			return prebuiltIncompatible(u.key, "effective profile SHA-256", expected, settings)
		}
	}
	if component.Kind == "header-only" {
		return nil
	}
	options := component.Options
	type stringSetting struct{ name, want, have string }
	settings := []stringSetting{
		{"CPU", p.profile.CPU, options.CPU},
		{"LTO", p.profile.LTO, options.LTO},
	}
	if u.cStandard != "" {
		settings = append(settings, stringSetting{"C standard", u.cStandard, options.CStandard})
	}
	if u.cxx && !u.cABIBoundary() {
		want := u.standard
		if want == "" {
			want = p.profile.CXXStandard
		}
		if want != "" {
			settings = append(settings, stringSetting{"C++ standard", want, options.CXXStandard})
		}
		settings = append(settings, stringSetting{"C++ runtime", p.runtime, component.Runtime})
		if prebuiltBool(u.exceptions, true) != prebuiltBool(options.Exceptions, true) {
			return prebuiltIncompatible(u.key, "exceptions", prebuiltBool(u.exceptions, true), prebuiltBool(options.Exceptions, true))
		}
		if prebuiltBool(u.rtti, true) != prebuiltBool(options.RTTI, true) {
			return prebuiltIncompatible(u.key, "RTTI", prebuiltBool(u.rtti, true), prebuiltBool(options.RTTI, true))
		}
	}
	if prebuiltBool(p.profile.Assertions, false) != prebuiltBool(options.Assertions, false) {
		return prebuiltIncompatible(u.key, "assertions", prebuiltBool(p.profile.Assertions, false), prebuiltBool(options.Assertions, false))
	}
	if component.BinaryABI == nil && !slices.Equal(p.profile.Sanitize, options.Sanitize) {
		return prebuiltIncompatible(u.key, "sanitizers", p.profile.Sanitize, options.Sanitize)
	}
	for _, setting := range settings {
		if setting.want != setting.have {
			return prebuiltIncompatible(u.key, setting.name, setting.want, setting.have)
		}
	}
	return nil
}

func prebuiltBool(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func inspectPrebuiltComponent(ctx context.Context, target string, sdk *prebuiltUnit) ([]prebuiltImage, error) {
	c := sdk.component
	key := c.Package + "/" + c.Name
	if c.Kind == "header-only" {
		if c.Library != "" || c.ImportLibrary != "" || len(c.RuntimeFiles) != 0 {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: header-only SDK component %s declares binary assets", key)
		}
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	main, implib := outputNames(target, &unit{name: c.Name, kind: c.Kind})
	if main == "" || c.Library != filepath.ToSlash(main) || c.ImportLibrary != filepath.ToSlash(implib) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s has an invalid SDK library or import library path for %s", key, target)
	}
	source, err := sdk.verifiedFile(c.Library)
	if err != nil {
		return nil, err
	}
	if c.Kind == "staticlib" {
		if len(c.RuntimeFiles) != 0 {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: static SDK component %s declares runtime files", key)
		}
		if err := validateNativeArchive(target, source, c.Options.LTO, ""); err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s static library %q: %w", key, c.Library, err)
		}
		if err := sdk.verifyCABIExports(target, source, true); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if c.Kind != "sharedlib" {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid SDK component kind %q", c.Kind)
	}
	if err := sdk.verifyCABIExports(target, source, false); err != nil {
		return nil, err
	}
	if c.ImportLibrary != "" {
		importPath, err := sdk.verifiedFile(c.ImportLibrary)
		if err != nil {
			return nil, err
		}
		if err := validateNativeArchive(target, importPath, "", path.Base(c.Library)); err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s import library %q: %w", key, c.ImportLibrary, err)
		}
	}
	var images []prebuiltImage
	for _, name := range append([]string{c.Library}, c.RuntimeFiles...) {
		if name != c.Library {
			source, err = sdk.verifiedFile(name)
			if err != nil {
				return nil, err
			}
		}
		image, err := bininspect.Inspect(target, source, false)
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s invalid SDK runtime %q: %w", key, name, err)
		}
		if err := checkPrebuiltLoader(target, name, image); err != nil {
			return nil, err
		}
		if c.CABI {
			for _, imported := range image.Imports {
				if cXXRuntimeImport(imported) {
					return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: %s imports %q through its C ABI boundary", key, imported)
				}
			}
		}
		images = append(images, prebuiltImage{name: path.Base(name), file: source, image: image})
	}
	return images, nil
}

func (sdk *prebuiltUnit) verifyCABIExports(target, file string, archive bool) error {
	if sdk.contract == nil {
		return nil
	}
	var definitions map[string]bool
	var err error
	if archive {
		definitions, err = readCABIArchive(model.OSForTarget(target), file)
	} else {
		var image cABIImage
		image, err = readCABIImage(model.OSForTarget(target), file, false)
		definitions = image.functions
	}
	if err != nil {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: SDK C ABI exports %s: %w", file, err)
	}
	if len(definitions) != len(sdk.contract.Exports) {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: SDK C ABI export count differs from its recipe: %s", file)
	}
	for _, name := range sdk.contract.Exports {
		if !definitions[name] {
			return fmt.Errorf("RUNTIME_ABI_CONFLICT: SDK C ABI function %s is absent from %s", name, file)
		}
	}
	return nil
}

func checkPrebuiltLoader(target, name string, image bininspect.Image) error {
	base := path.Base(name)
	switch target {
	case platform.LinuxTarget:
		if image.Identity != base {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK library %q has ELF SONAME %q", name, image.Identity)
		}
		for _, entry := range image.Search {
			if entry != "$ORIGIN" && entry != "${ORIGIN}" {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK library %q uses ELF runpath %q", name, entry)
			}
		}
	case platform.MacOSTarget:
		if image.Identity != "@rpath/"+base {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK library %q has Mach-O install name %q", name, image.Identity)
		}
		for _, entry := range image.Search {
			if entry != "@loader_path" {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK library %q uses Mach-O runpath %q", name, entry)
			}
		}
	}
	return nil
}

func (sdk *prebuiltUnit) verifiedFile(name string) (string, error) {
	file, ok := sdk.sdk.Files[name]
	if !ok || !exportRelative(name) || !exportDigestName(file.SHA256) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: unowned SDK file %q", name)
	}
	disk := sdk.file(name)
	sum, mode, err := readProduct(disk)
	if err != nil || sum != file.SHA256 || mode&0o111 != file.Mode&0o111 {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: SDK file %q differs from its file inventory", name)
	}
	return disk, nil
}

func prebuiltRuntimeKey(target, name string) string {
	if target == platform.WindowsTarget || target == platform.MSVCTarget {
		return strings.ToLower(name)
	}
	return name
}

func validateNativeArchive(target, file, lto, dll string) error {
	var members, imports int
	err := walkNativeArchive(file, func(_ string, member io.ReaderAt) error {
		members++
		var magic [4]byte
		if _, err := member.ReadAt(magic[:], 0); err != nil {
			return err
		}
		if magic == [4]byte{'B', 'C', 0xc0, 0xde} || magic == [4]byte{0xde, 0xc0, 0x17, 0x0b} {
			if dll == "" && (lto == "thin" || lto == "full") {
				return nil
			}
			return fmt.Errorf("unexpected LLVM bitcode archive member")
		}
		switch target {
		case platform.LinuxTarget:
			f, err := elf.NewFile(member)
			if err != nil || f.Type != elf.ET_REL || f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB {
				return fmt.Errorf("expected an ELF x86-64 object")
			}
		case platform.MacOSTarget:
			f, err := macho.NewFile(member)
			if err != nil || f.Type != macho.TypeObj || f.Cpu != macho.CpuArm64 || f.Magic != macho.Magic64 {
				return fmt.Errorf("expected an ARM64 Mach-O object")
			}
		case platform.WindowsTarget, platform.MSVCTarget:
			count, err := inspectCOFFMember(member, magic, dll)
			if err != nil {
				return err
			}
			imports += count
		default:
			return fmt.Errorf("unsupported native archive target %q", target)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if members == 0 || dll != "" && imports == 0 {
		return fmt.Errorf("archive has no native members or matching DLL imports")
	}
	return nil
}

func inspectCOFFMember(member io.ReaderAt, magic [4]byte, dll string) (int, error) {
	if magic == [4]byte{0, 0, 0xff, 0xff} {
		var header [20]byte
		if _, err := member.ReadAt(header[:], 0); err != nil {
			return 0, err
		}
		if dll == "" || binary.LittleEndian.Uint16(header[6:]) != pe.IMAGE_FILE_MACHINE_AMD64 {
			return 0, fmt.Errorf("unexpected COFF import record")
		}
		size := binary.LittleEndian.Uint32(header[12:])
		if size < 3 || size > 1<<16 {
			return 0, fmt.Errorf("invalid COFF import record length")
		}
		data := make([]byte, size)
		if _, err := member.ReadAt(data, int64(len(header))); err != nil {
			return 0, err
		}
		_, tail, hasSymbol := bytes.Cut(data, []byte{0})
		name, _, hasDLL := bytes.Cut(tail, []byte{0})
		if !hasSymbol || !hasDLL || !strings.EqualFold(string(name), dll) {
			return 0, fmt.Errorf("COFF import refers to %q, expected %q", name, dll)
		}
		return 1, nil
	}
	f, err := pe.NewFile(member)
	if err != nil || f.OptionalHeader != nil || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		return 0, fmt.Errorf("expected a COFF x64 object")
	}
	if dll == "" {
		for _, section := range f.Sections {
			if strings.HasPrefix(section.Name, ".idata$") {
				return 0, fmt.Errorf("COFF import library used as a static archive")
			}
		}
		return 0, nil
	}
	for _, section := range f.Sections {
		if section.Name == ".idata$7" && section.Size > 0 && section.Size <= 4096 {
			data, err := section.Data()
			if err != nil {
				return 0, err
			}
			if strings.EqualFold(string(bytes.TrimRight(data, "\x00")), dll) {
				return 1, nil
			}
		}
	}
	return 0, nil
}
