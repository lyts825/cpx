package build

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
)

type cABIImage struct {
	functions map[string]bool
	imports   []string
}

func checkCABIBinary(target string, u *unit, objects []actioncache.Input, library string) error {
	system := model.OSForTarget(target)
	image, err := readCABIImage(system, library, false)
	if err != nil {
		return cABIConflict(u, "read linked C ABI library: %v", err)
	}
	names := make([]string, 0, len(image.functions))
	for name := range image.functions {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(u.cABI.exports, names) {
		return cABIConflict(u, "declared exports %q differ from linked exports %q", u.cABI.exports, names)
	}
	for _, name := range u.cABI.exports {
		if !image.functions[name] {
			return cABIConflict(u, "linked export %q is not a local function", name)
		}
	}
	defined := make(map[string]bool, len(names))
	for _, object := range objects {
		definitions, err := readCABIImage(system, object.Path, true)
		if err != nil {
			return cABIConflict(u, "read compiled C definitions: %v", err)
		}
		for _, name := range names {
			defined[name] = defined[name] || definitions.functions[name]
		}
	}
	for _, name := range names {
		if !defined[name] {
			return cABIConflict(u, "export %q must be defined by this library's own C sources", name)
		}
	}
	for _, imported := range image.imports {
		if cXXRuntimeImport(imported) {
			return cABIConflict(u, "C ABI library imports C++ runtime component %q", imported)
		}
	}
	return nil
}

func cXXRuntimeImport(imported string) bool {
	name := strings.ToLower(path.Base(strings.ReplaceAll(imported, `\`, "/")))
	return slices.ContainsFunc([]string{"libc++", "libstdc++", "libcpx-cxx", "libunwind", "libgcc_s", "msvcp", "vcruntime"},
		func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

func readCABIImage(system, file string, object bool) (cABIImage, error) {
	input, err := os.Open(file)
	if err != nil {
		return cABIImage{}, err
	}
	defer input.Close()
	return readCABISymbols(system, input, object)
}

func readCABISymbols(system string, input io.ReaderAt, object bool) (cABIImage, error) {
	if object {
		var magic [4]byte
		if _, err := input.ReadAt(magic[:], 0); err == nil &&
			(magic == [4]byte{'B', 'C', 0xc0, 0xde} || magic == [4]byte{0xde, 0xc0, 0x17, 0x0b}) {
			return cABIImage{}, fmt.Errorf("C ABI requires native objects without LTO bitcode")
		}
	}
	switch system {
	case "windows":
		return readCABICOFF(input, object)
	case "linux":
		return readCABILinux(input, object)
	case "macos":
		return readCABIMach(input, object)
	default:
		return cABIImage{}, fmt.Errorf("unsupported C ABI image format for %s", system)
	}
}

func readCABILinux(input io.ReaderAt, object bool) (cABIImage, error) {
	result := cABIImage{functions: make(map[string]bool)}
	f, err := elf.NewFile(input)
	if err != nil {
		return result, err
	}
	var symbols []elf.Symbol
	if object {
		if f.Type != elf.ET_REL || f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 {
			return result, fmt.Errorf("expected a native ELF x86-64 object")
		}
		for _, section := range f.Sections {
			if strings.HasPrefix(section.Name, ".gnu.lto_") || section.Name == ".llvmbc" {
				return result, fmt.Errorf("C ABI requires native objects without LTO bitcode")
			}
		}
		symbols, err = f.Symbols()
	} else {
		if f.Type != elf.ET_DYN {
			return result, fmt.Errorf("expected an ELF shared library")
		}
		result.imports, err = f.ImportedLibraries()
		if err != nil {
			return result, err
		}
		symbols, err = f.DynamicSymbols()
	}
	if err != nil {
		return result, err
	}
	for _, symbol := range symbols {
		binding, visibility := elf.ST_BIND(symbol.Info), elf.ST_VISIBILITY(symbol.Other)
		if symbol.Section != elf.SHN_UNDEF && binding != elf.STB_LOCAL && (object || visibility == elf.STV_DEFAULT || visibility == elf.STV_PROTECTED) {
			result.functions[symbol.Name] = elf.ST_TYPE(symbol.Info) == elf.STT_FUNC && binding == elf.STB_GLOBAL
		}
	}
	return result, nil
}

func readCABIMach(input io.ReaderAt, object bool) (cABIImage, error) {
	result := cABIImage{functions: make(map[string]bool)}
	f, err := macho.NewFile(input)
	if err != nil {
		return result, err
	}
	if f.Symtab == nil {
		return result, fmt.Errorf("Mach-O symbol table is missing")
	}
	symbols := f.Symtab.Syms
	if object {
		if f.Type != macho.TypeObj || f.Cpu != macho.CpuArm64 {
			return result, fmt.Errorf("expected a native Mach-O ARM64 object")
		}
		for _, section := range f.Sections {
			if section.Seg == "__LLVM" && section.Name == "__bitcode" {
				return result, fmt.Errorf("C ABI requires native objects without LTO bitcode")
			}
		}
	} else {
		if f.Type != macho.TypeDylib || f.Dysymtab == nil {
			return result, fmt.Errorf("expected a Mach-O dynamic library with a dynamic symbol table")
		}
		first := uint64(f.Dysymtab.Iextdefsym)
		end := first + uint64(f.Dysymtab.Nextdefsym)
		if end > uint64(len(symbols)) {
			return result, fmt.Errorf("invalid Mach-O external defined symbol range")
		}
		symbols = symbols[first:end]
		result.imports, err = f.ImportedLibraries()
		if err != nil {
			return result, err
		}
		for _, load := range f.Loads {
			data := load.Raw()
			if len(data) >= 8 && f.ByteOrder.Uint32(data) == 0x8000001f { // LC_REEXPORT_DYLIB
				return result, fmt.Errorf("Mach-O C ABI library reexports another dynamic library")
			}
		}
	}
	for _, symbol := range symbols {
		const external, kindMask, sectionDefinition, stab = 0x01, 0x0e, 0x0e, 0xe0
		kind := symbol.Type & kindMask
		const absolute, indirect, undefined = 0x02, 0x0a, 0x00
		defined := kind == sectionDefinition || kind == absolute || kind == indirect || kind == undefined && symbol.Value != 0
		if symbol.Type&external == 0 || symbol.Type&stab != 0 || object && !defined {
			continue
		}
		section := int(symbol.Sect) - 1
		const instructions = 0x80000400 // S_ATTR_PURE_INSTRUCTIONS | S_ATTR_SOME_INSTRUCTIONS
		const weakDefinition = 0x0080   // N_WEAK_DEF
		function := symbol.Type&kindMask == sectionDefinition && symbol.Desc&weakDefinition == 0 &&
			section >= 0 && section < len(f.Sections) && f.Sections[section].Flags&instructions != 0
		result.functions[strings.TrimPrefix(symbol.Name, "_")] = function
	}
	return result, nil
}

func readCABICOFF(input io.ReaderAt, object bool) (cABIImage, error) {
	result := cABIImage{functions: make(map[string]bool)}
	f, err := pe.NewFile(input)
	if err != nil {
		return result, err
	}
	if object {
		if f.OptionalHeader != nil || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
			return result, fmt.Errorf("expected a native COFF x64 object")
		}
		for _, section := range f.Sections {
			if section.Name == ".llvmbc" {
				return result, fmt.Errorf("C ABI requires native objects without LTO bitcode")
			}
		}
		for _, symbol := range f.Symbols {
			const external, weakExternal, absolute = 2, 105, -1
			defined := symbol.SectionNumber > 0 || symbol.SectionNumber == absolute || symbol.SectionNumber == 0 && symbol.Value != 0
			if defined && (symbol.StorageClass == external || symbol.StorageClass == weakExternal) {
				result.functions[symbol.Name] = symbol.SectionNumber > 0 && symbol.StorageClass == external && symbol.Type&0x20 != 0
			}
		}
		return result, nil
	}
	opt, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || f.Characteristics&pe.IMAGE_FILE_DLL == 0 || opt.NumberOfRvaAndSizes < 1 {
		return result, fmt.Errorf("expected a Windows x64 DLL with an export table")
	}
	exports := opt.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	head, err := cABIPERange(f, exports.VirtualAddress, 40, false)
	if err != nil || exports.Size < 40 {
		return result, fmt.Errorf("invalid PE export table")
	}
	u32 := binary.LittleEndian.Uint32
	count := u32(head[24:])
	if count == 0 || count > 1<<20 || count != u32(head[20:]) {
		return result, fmt.Errorf("invalid PE export counts or ordinal-only exports")
	}
	addresses, err := cABIPERange(f, u32(head[28:]), int(count)*4, false)
	if err != nil {
		return result, err
	}
	names, err := cABIPERange(f, u32(head[32:]), int(count)*4, false)
	if err != nil {
		return result, err
	}
	ordinals, err := cABIPERange(f, u32(head[36:]), int(count)*2, false)
	if err != nil {
		return result, err
	}
	seen := make(map[uint16]bool, count)
	for i := range int(count) {
		ordinal := binary.LittleEndian.Uint16(ordinals[i*2:])
		if uint32(ordinal) >= count || seen[ordinal] {
			return result, fmt.Errorf("invalid or repeated PE export ordinal")
		}
		seen[ordinal] = true
		name, err := cABIPEString(f, u32(names[i*4:]))
		if err != nil {
			return result, err
		}
		if _, exists := result.functions[name]; exists {
			return result, fmt.Errorf("repeated PE export %q", name)
		}
		rva := u32(addresses[int(ordinal)*4:])
		forwarded := uint64(rva) >= uint64(exports.VirtualAddress) && uint64(rva) < uint64(exports.VirtualAddress)+uint64(exports.Size)
		section, _ := cABIPESection(f, rva)
		result.functions[name] = !forwarded && section != nil && section.Characteristics&pe.IMAGE_SCN_MEM_EXECUTE != 0
	}
	result.imports, err = cABIPEImports(f, opt)
	return result, err
}

func cABIPEImports(f *pe.File, opt *pe.OptionalHeader64) ([]string, error) {
	var names []string
	for _, table := range []struct{ index, size, nameOffset int }{
		{pe.IMAGE_DIRECTORY_ENTRY_IMPORT, 20, 12}, {pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT, 32, 4},
	} {
		if int(opt.NumberOfRvaAndSizes) <= table.index {
			continue
		}
		directory := opt.DataDirectory[table.index]
		if directory.VirtualAddress == 0 && directory.Size == 0 {
			continue
		}
		if directory.Size < uint32(table.size) || directory.Size > 1<<20 {
			return nil, fmt.Errorf("invalid PE import directory")
		}
		data, err := cABIPERange(f, directory.VirtualAddress, int(directory.Size), false)
		if err != nil {
			return nil, err
		}
		zero := make([]byte, table.size)
		for {
			if len(data) < table.size {
				return nil, fmt.Errorf("unterminated PE import table")
			}
			if bytes.Equal(data[:table.size], zero) {
				break
			}
			rva := binary.LittleEndian.Uint32(data[table.nameOffset:])
			if table.index == pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT && binary.LittleEndian.Uint32(data)&1 == 0 {
				if uint64(rva) <= opt.ImageBase {
					return nil, fmt.Errorf("invalid PE delayed import address")
				}
				rva = uint32(uint64(rva) - opt.ImageBase)
			}
			name, err := cABIPEString(f, rva)
			if err != nil {
				return nil, err
			}
			names = append(names, name)
			data = data[table.size:]
		}
	}
	return names, nil
}

func cABIPESection(f *pe.File, rva uint32) (*pe.Section, int64) {
	if rva != 0 {
		for _, section := range f.Sections {
			if rva >= section.VirtualAddress && rva-section.VirtualAddress < section.Size && section.Offset != 0 {
				return section, int64(rva - section.VirtualAddress)
			}
		}
	}
	return nil, 0
}

func cABIPERange(f *pe.File, rva uint32, size int, partial bool) ([]byte, error) {
	section, offset := cABIPESection(f, rva)
	if section == nil || !partial && int64(size) > int64(section.Size)-offset {
		return nil, fmt.Errorf("PE address %#x refers outside backed sections", rva)
	}
	data := make([]byte, min(int64(size), int64(section.Size)-offset))
	_, err := section.ReadAt(data, offset)
	return data, err
}

func cABIPEString(f *pe.File, rva uint32) (string, error) {
	data, err := cABIPERange(f, rva, 512, true)
	if err != nil {
		return "", err
	}
	end := bytes.IndexByte(data, 0)
	if end <= 0 {
		return "", fmt.Errorf("unterminated or empty PE symbol/library name")
	}
	return string(data[:end]), nil
}
