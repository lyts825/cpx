package bininspect

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"io"
)

// inspectPE 核实 Windows x64 映像的 DLL 属性及可执行标志，合并即时与延迟导入，
// 并记录安全目录是否非空。
func inspectPE(filename string, executable bool) (Image, error) {
	var result Image
	f, err := pe.Open(filename)
	if err != nil {
		return result, err
	}
	defer f.Close()
	optional, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		return result, fmt.Errorf("expected a Windows x64 image")
	}
	isDLL := f.Characteristics&pe.IMAGE_FILE_DLL != 0
	if isDLL == executable || f.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 {
		return result, fmt.Errorf("unexpected PE image type")
	}
	tables := []struct {
		index, descriptorSize, nameOffset int
	}{
		{pe.IMAGE_DIRECTORY_ENTRY_IMPORT, 20, 12},
		{pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT, 32, 4},
	}
	for _, table := range tables {
		if optional.NumberOfRvaAndSizes <= uint32(table.index) {
			continue
		}
		directory := optional.DataDirectory[table.index]
		if directory.VirtualAddress == 0 && directory.Size == 0 {
			continue
		}
		imports, err := peImports(f, optional, directory, table.descriptorSize, table.nameOffset)
		if err != nil {
			return result, err
		}
		result.Imports = append(result.Imports, imports...)
	}
	if optional.NumberOfRvaAndSizes > pe.IMAGE_DIRECTORY_ENTRY_SECURITY {
		result.Signature = optional.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].Size != 0
	}
	return result, nil
}

// peImports 按导入表类型指定的描述符长度与名称偏移读取依赖库名，
// 必须遇到全零描述符才正常结束。
func peImports(f *pe.File, optional *pe.OptionalHeader64, directory pe.DataDirectory, descriptorSize, nameOffset int) ([]string, error) {
	if directory.VirtualAddress == 0 || directory.Size < uint32(descriptorSize) || directory.Size > 1<<20 {
		return nil, fmt.Errorf("invalid PE import directory")
	}
	r, err := peRVA(f, directory.VirtualAddress, int64(directory.Size))
	if err != nil {
		return nil, err
	}
	var imports []string
	descriptor := make([]byte, descriptorSize)
	terminator := make([]byte, descriptorSize)
	for {
		if _, err := io.ReadFull(r, descriptor); err != nil {
			return nil, fmt.Errorf("unterminated PE import directory: %w", err)
		}
		if bytes.Equal(descriptor, terminator) {
			return imports, nil
		}
		nameRVA := binary.LittleEndian.Uint32(descriptor[nameOffset:])
		// 旧式延迟导入表可能存放虚拟地址。只有属性表明未使用相对地址时才减去映像基址。
		if descriptorSize == 32 && binary.LittleEndian.Uint32(descriptor)&1 == 0 {
			address := uint64(nameRVA)
			if address <= optional.ImageBase {
				return nil, fmt.Errorf("invalid address in PE delay-import directory")
			}
			nameRVA = uint32(address - optional.ImageBase)
		}
		if nameRVA == 0 {
			return nil, fmt.Errorf("PE import has an empty library name")
		}
		nameReader, err := peRVA(f, nameRVA, 512)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(nameReader)
		if err != nil {
			return nil, err
		}
		end := bytes.IndexByte(data, 0)
		if end < 1 {
			return nil, fmt.Errorf("unterminated or empty PE library name")
		}
		imports = append(imports, string(data[:end]))
	}
}

// peRVA 将相对虚拟地址定位到实际存储在文件中的节，读取范围同时受节尾和调用方上限约束。
func peRVA(f *pe.File, rva uint32, limit int64) (io.Reader, error) {
	for _, section := range f.Sections {
		if rva < section.VirtualAddress {
			continue
		}
		offset := rva - section.VirtualAddress
		if offset >= section.Size || section.Offset == 0 {
			continue
		}
		remaining := int64(section.Size - offset)
		return io.NewSectionReader(section, int64(offset), min(remaining, limit)), nil
	}
	return nil, fmt.Errorf("PE import address %#x refers outside backed sections", rva)
}
