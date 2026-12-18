package bininspect

import (
	"bytes"
	"debug/elf"
	"fmt"
	"io"
	"strings"
)

// inspectELF 从 ELF 程序头判断目标架构和映像类别，检查解释器与动态段的唯一性，
// 再解析装载依赖。
func inspectELF(filename string, executable bool) (Image, error) {
	var result Image
	f, err := elf.Open(filename)
	if err != nil {
		return result, err
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_X86_64 ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) {
		return result, fmt.Errorf("expected a Linux x86-64 ELF image")
	}
	if f.Type != elf.ET_DYN && (!executable || f.Type != elf.ET_EXEC) {
		return result, fmt.Errorf("unexpected ELF image type %s", f.Type)
	}
	var dynamic *elf.Prog
	hasInterpreter := false
	for _, program := range f.Progs {
		switch program.Type {
		case elf.PT_INTERP:
			if !executable || hasInterpreter {
				return result, fmt.Errorf("unexpected ELF interpreter segment")
			}
			if err := checkInterpreter(program); err != nil {
				return result, err
			}
			hasInterpreter = true
		case elf.PT_DYNAMIC:
			if dynamic != nil {
				return result, fmt.Errorf("multiple ELF dynamic segments")
			}
			dynamic = program
		}
	}
	// 没有动态段时，只接受有入口且不声明动态解释器的静态可执行文件。
	if dynamic == nil {
		if !executable || hasInterpreter || f.Entry == 0 {
			return result, fmt.Errorf("invalid static ELF image")
		}
		return result, nil
	}
	return readELFDynamic(f, dynamic, executable, hasInterpreter)
}

// checkInterpreter 校验解释器段的长度和完整路径，包括结尾的空字节，
// 使其符合支持的 glibc 部署基线。
func checkInterpreter(program *elf.Prog) error {
	const interpreter = "/lib64/ld-linux-x86-64.so.2\x00"
	if program.Filesz == 0 || program.Filesz > 1024 {
		return fmt.Errorf("invalid ELF interpreter segment")
	}
	data := make([]byte, int(program.Filesz))
	if _, err := io.ReadFull(program.Open(), data); err != nil {
		return err
	}
	if string(data) != interpreter {
		return fmt.Errorf("ELF interpreter %q is outside the Linux glibc baseline", bytes.TrimRight(data, "\x00"))
	}
	return nil
}

// dynamicEntry 表示一个 ELF64 动态段条目。Value 的含义由标签决定，
// 可能是地址、长度、标志或字符串偏移。
type dynamicEntry struct {
	Tag   elf.DynTag
	Value uint64
}

// readELFDynamic 逐项读取到 DT_NULL，收集依赖名、装载名、搜索路径与符号版本，
// 拒绝超出分发策略的装载选项。
func readELFDynamic(f *elf.File, dynamic *elf.Prog, executable, hasInterpreter bool) (Image, error) {
	var result Image
	if dynamic.Filesz < 16 || dynamic.Filesz%16 != 0 || dynamic.Filesz > 1<<20 {
		return result, fmt.Errorf("invalid ELF dynamic segment size")
	}
	var strAddress, strSize, flags, versionAddress, versionCount uint64
	var stringsToRead []dynamicEntry
	reader := dynamic.Open()
	for i := uint64(0); ; i++ {
		if i == dynamic.Filesz/16 {
			return result, fmt.Errorf("unterminated ELF dynamic segment")
		}
		var data [16]byte
		if _, err := io.ReadFull(reader, data[:]); err != nil {
			return result, err
		}
		entry := dynamicEntry{Tag: elf.DynTag(f.ByteOrder.Uint64(data[:8])), Value: f.ByteOrder.Uint64(data[8:])}
		if entry.Tag == elf.DT_NULL {
			break
		}
		switch entry.Tag {
		case elf.DT_STRTAB:
			strAddress = entry.Value
		case elf.DT_STRSZ:
			strSize = entry.Value
		case elf.DT_FLAGS_1:
			flags = entry.Value
		case elf.DT_VERNEED:
			versionAddress = entry.Value
		case elf.DT_VERNEEDNUM:
			versionCount = entry.Value
		// 标签的排列顺序没有保证，先保留字符串偏移，等字符串表地址和长度都确定后再读取。
		case elf.DT_NEEDED, elf.DT_FILTER, elf.DT_AUXILIARY, elf.DT_SONAME, elf.DT_RPATH, elf.DT_RUNPATH:
			stringsToRead = append(stringsToRead, entry)
		case elf.DT_AUDIT, elf.DT_DEPAUDIT:
			return result, fmt.Errorf("ELF audit libraries fall outside the distribution loader policy")
		}
	}
	const (
		df1NoDefaultLib = 0x800
		df1PIE          = 0x08000000
	)
	if flags&df1NoDefaultLib != 0 {
		return result, fmt.Errorf("ELF image disables system library lookup")
	}
	// ET_DYN 也可能是位置无关的可执行文件，需结合入口、解释器与 PIE 标志判断其用途。
	if executable {
		if f.Entry == 0 || f.Type == elf.ET_DYN && !hasInterpreter && flags&df1PIE == 0 {
			return result, fmt.Errorf("ELF image does not identify an executable entry point")
		}
	} else if flags&df1PIE != 0 {
		return result, fmt.Errorf("ELF runtime is a position-independent executable")
	}
	if len(stringsToRead) == 0 && versionCount == 0 {
		return result, nil
	}
	if strSize == 0 || strSize > 1<<26 {
		return result, fmt.Errorf("invalid ELF dynamic string table size")
	}
	data := elfLoadSegment(f, strAddress)
	if data == nil || strSize > uint64(data.Size()) {
		return result, fmt.Errorf("ELF dynamic string table is outside backed load segments")
	}
	table := io.NewSectionReader(data, 0, int64(strSize))
	var rpath, runpath []string
	for _, entry := range stringsToRead {
		value, err := elfDynamicString(table, entry.Value)
		if err != nil {
			return result, fmt.Errorf("%s: %w", entry.Tag, err)
		}
		switch entry.Tag {
		case elf.DT_NEEDED, elf.DT_FILTER, elf.DT_AUXILIARY:
			result.Imports = append(result.Imports, value)
		case elf.DT_SONAME:
			result.Identity = value
		case elf.DT_RPATH:
			rpath = append(rpath, strings.Split(value, ":")...)
		case elf.DT_RUNPATH:
			runpath = append(runpath, strings.Split(value, ":")...)
		}
	}
	// RUNPATH 存在时优先使用它，只有缺失时才回退到 RPATH。
	result.Search = runpath
	if len(runpath) == 0 {
		result.Search = rpath
	}
	if versionCount != 0 {
		var err error
		result.GLIBC, err = elfGLIBC(f, elfLoadSegment(f, versionAddress), table, versionCount)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// elfLoadSegment 从虚拟地址定位 PT_LOAD 中实际存储的字节，仅返回到文件段结尾的受限读取器。
func elfLoadSegment(f *elf.File, address uint64) *io.SectionReader {
	for _, program := range f.Progs {
		if program.Type != elf.PT_LOAD || address < program.Vaddr || program.Filesz > 1<<63-1 {
			continue
		}
		offset := address - program.Vaddr
		if offset < program.Filesz {
			return io.NewSectionReader(program, int64(offset), int64(program.Filesz-offset))
		}
	}
	return nil
}

// elfDynamicString 在动态字符串表内按偏移限量读取，以首个空字节为界，
// 拒绝越界、空串和未终止字符串。
func elfDynamicString(table *io.SectionReader, offset uint64) (string, error) {
	if offset >= uint64(table.Size()) {
		return "", fmt.Errorf("ELF dynamic string offset is outside the table")
	}
	length := min(table.Size()-int64(offset), 4096)
	data, err := io.ReadAll(io.NewSectionReader(table, int64(offset), length))
	if err != nil {
		return "", err
	}
	end := bytes.IndexByte(data, 0)
	if end < 1 {
		return "", fmt.Errorf("empty or unterminated ELF dynamic string")
	}
	return string(data[:end]), nil
}

// elfGLIBC 遍历版本依赖表及其辅助记录，按数值选择所有 GLIBC_ 符号需求中最高的版本。
func elfGLIBC(f *elf.File, needs, stringsTable *io.SectionReader, count uint64) (string, error) {
	if needs == nil || count > 4096 {
		return "", fmt.Errorf("invalid ELF symbol version table")
	}
	largest, label := version{}, ""
	var offset int64
	var data [16]byte
	for i := uint64(0); i < count; i++ {
		if _, err := needs.ReadAt(data[:], offset); err != nil {
			return "", fmt.Errorf("ELF version dependency %d: %w", i, err)
		}
		format := f.ByteOrder.Uint16(data[0:2])
		versions := f.ByteOrder.Uint16(data[2:4])
		aux := f.ByteOrder.Uint32(data[8:12])
		next := f.ByteOrder.Uint32(data[12:16])
		if format != 1 || versions == 0 || aux < 16 || (i+1 < count && next < 16) {
			return "", fmt.Errorf("invalid ELF version dependency %d", i)
		}
		// 首条辅助记录相对主记录定位，后续项相对当前辅助记录推进。非末项的步长必须覆盖完整记录。
		entry := offset + int64(aux)
		for j := uint16(0); j < versions; j++ {
			if _, err := needs.ReadAt(data[:], entry); err != nil {
				return "", fmt.Errorf("ELF symbol version %d: %w", j, err)
			}
			name, err := elfDynamicString(stringsTable, uint64(f.ByteOrder.Uint32(data[8:12])))
			if err != nil {
				return "", err
			}
			if suffix, ok := strings.CutPrefix(name, "GLIBC_"); ok {
				value, err := parseVersion(suffix)
				if err != nil {
					return "", fmt.Errorf("unsupported glibc version dependency %q", name)
				}
				if value.newerThan(largest) {
					largest, label = value, suffix
				}
			}
			step := f.ByteOrder.Uint32(data[12:16])
			if j+1 < versions && step < 16 {
				return "", fmt.Errorf("invalid ELF version auxiliary record")
			}
			entry += int64(step)
		}
		offset += int64(next)
	}
	return label, nil
}
