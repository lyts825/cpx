package bundle

import (
	"bytes"
	"debug/macho"
	"fmt"
)

const (
	lcLoadDylib         = 0xc
	lcIDDylib           = 0xd
	lcLoadDyld          = 0xe
	lcLoadWeakDylib     = 0x80000018
	lcRpath             = 0x8000001c
	lcCodeSignature     = 0x1d
	lcReexportDylib     = 0x8000001f
	lcLazyLoadDylib     = 0x20
	lcLoadUpwardDylib   = 0x80000023
	lcVersionMinMacOS   = 0x24
	lcVersionMinIPhone  = 0x25
	lcDyldEnvironment   = 0x27
	lcVersionMinTVOS    = 0x2f
	lcVersionMinWatchOS = 0x30
	lcBuildVersion      = 0x32
	platformMacOS       = 1
	machTypeBundle      = 8
)

func inspectMachO(filename string, executable bool) (binaryInfo, error) {
	if f, err := macho.Open(filename); err == nil {
		defer f.Close()
		return readMachO(f, executable)
	} else {
		fat, fatErr := macho.OpenFat(filename)
		if fatErr == macho.ErrNotFat {
			return binaryInfo{}, err
		}
		if fatErr != nil {
			return binaryInfo{}, fatErr
		}
		defer fat.Close()
		for _, arch := range fat.Arches {
			if arch.Cpu == macho.CpuArm64 {
				return readMachO(arch.File, executable)
			}
		}
		return binaryInfo{}, fmt.Errorf("universal Mach-O has no ARM64 slice")
	}
}

func readMachO(f *macho.File, executable bool) (binaryInfo, error) {
	var result binaryInfo
	if f.Cpu != macho.CpuArm64 || f.Magic != macho.Magic64 {
		return result, fmt.Errorf("expected an ARM64 Mach-O image")
	}
	if executable && f.Type != macho.TypeExec || !executable && f.Type != macho.TypeDylib && f.Type != machTypeBundle {
		return result, fmt.Errorf("unexpected Mach-O image type %s", f.Type)
	}
	for _, command := range f.Loads {
		data := command.Raw()
		if len(data) < 8 {
			return result, fmt.Errorf("truncated Mach-O load command")
		}
		kind := f.ByteOrder.Uint32(data[:4])
		switch kind {
		case lcLoadDylib, lcLoadWeakDylib, lcReexportDylib, lcLazyLoadDylib, lcLoadUpwardDylib, lcIDDylib, lcRpath, lcLoadDyld:
			minimum := 24
			if kind == lcRpath || kind == lcLoadDyld {
				minimum = 12
			}
			if len(data) < minimum {
				return result, fmt.Errorf("truncated Mach-O library load command")
			}
			offset := uint64(f.ByteOrder.Uint32(data[8:12]))
			if offset < uint64(minimum) || offset >= uint64(len(data)) {
				return result, fmt.Errorf("Mach-O load command string offset is outside the command")
			}
			end := bytes.IndexByte(data[offset:], 0)
			if end < 1 {
				return result, fmt.Errorf("empty or unterminated Mach-O load command string")
			}
			name := string(data[offset : offset+uint64(end)])
			switch kind {
			case lcRpath:
				result.search = append(result.search, name)
			case lcIDDylib:
				result.identity = name
			case lcLoadDyld:
				if name != "/usr/lib/dyld" {
					return result, fmt.Errorf("Mach-O loader %q is outside the macOS baseline", name)
				}
			default:
				result.imports = append(result.imports, name)
			}
		case lcVersionMinMacOS:
			if len(data) < 16 {
				return result, fmt.Errorf("truncated Mach-O minimum-version command")
			}
			result.minimumOS = macVersion(f.ByteOrder.Uint32(data[8:12]))
		case lcBuildVersion:
			if len(data) < 24 {
				return result, fmt.Errorf("truncated Mach-O build version command")
			}
			if f.ByteOrder.Uint32(data[8:12]) != platformMacOS {
				return result, fmt.Errorf("Mach-O build platform is outside the macOS baseline")
			}
			result.minimumOS = macVersion(f.ByteOrder.Uint32(data[12:16]))
		case lcVersionMinIPhone, lcVersionMinTVOS, lcVersionMinWatchOS:
			return result, fmt.Errorf("Mach-O minimum-version command is for a non-macOS platform")
		case lcDyldEnvironment:
			return result, fmt.Errorf("Mach-O image embeds a dynamic loader environment override")
		case lcCodeSignature:
			if len(data) < 16 || f.ByteOrder.Uint32(data[8:12]) == 0 || f.ByteOrder.Uint32(data[12:16]) == 0 {
				return result, fmt.Errorf("invalid Mach-O code signature command")
			}
			result.signature = true
		}
	}
	if result.minimumOS == "" {
		return result, fmt.Errorf("Mach-O image has no macOS deployment target")
	}
	if !result.signature {
		return result, fmt.Errorf("ARM64 Mach-O image has no code signature command")
	}
	return result, nil
}

func macVersion(version uint32) string {
	return fmt.Sprintf("%d.%d.%d", version>>16, (version>>8)&255, version&255)
}
