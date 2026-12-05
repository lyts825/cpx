package build

import (
	"context"
	"debug/macho"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

const objcRuntimeStub = platform.DarwinSDKDirectory + "/usr/lib/libobjc.tbd"
const objcRuntimeInstallName = "/usr/lib/libobjc.A.dylib"

func objcLinkRuntime(tools *toolchain.Tools, u *unit, names []string) (string, error) {
	if tools.Target != model.MacOSTarget || slices.ContainsFunc(names, func(name string) bool {
		return strings.TrimPrefix(name, "sys:") == "objc"
	}) {
		return "", nil
	}
	if u.objc || slices.ContainsFunc(u.linkInputs(), func(lib *unit) bool {
		return lib.kind == "staticlib" && lib.objc
	}) {
		return objcRuntimeFile(tools)
	}
	return "", nil
}

func objcRuntimeFile(tools *toolchain.Tools) (string, error) {
	if file, ok := tools.VerifiedFile(objcRuntimeStub); ok {
		return file, nil
	}
	return "", fmt.Errorf("TARGET_RESOURCE_MISSING: embedded toolchain %s lacks the verified Darwin Objective-C runtime stub %s", tools.ID, objcRuntimeStub)
}

func objcRuntimeSymbol(name string) bool {
	return strings.HasPrefix(name, "_objc_") || strings.HasPrefix(name, "__objc_") ||
		strings.HasPrefix(name, "_OBJC_CLASS_$_") || strings.HasPrefix(name, "_OBJC_METACLASS_$_") ||
		strings.HasPrefix(name, "_OBJC_EHTYPE_$_") || strings.HasPrefix(name, "_OBJC_IVAR_$_") ||
		strings.HasPrefix(name, "_sel_get") || strings.HasPrefix(name, "_sel_register") ||
		strings.HasPrefix(name, "_class_get") || strings.HasPrefix(name, "_object_get") ||
		strings.HasPrefix(name, "_method_get") || strings.HasPrefix(name, "_protocol_get") ||
		strings.HasPrefix(name, "_ivar_get")
}

func objcUnresolved(err error) bool {
	for _, line := range strings.Split(err.Error(), "\n") {
		if _, name, ok := strings.Cut(line, "undefined symbol: "); ok && objcRuntimeSymbol(strings.TrimSpace(name)) {
			return true
		}
		if name, _, ok := strings.Cut(strings.TrimSpace(line), "\", referenced from:"); ok &&
			objcRuntimeSymbol(strings.TrimPrefix(name, "\"")) {
			return true
		}
	}
	return false
}

func exportObjCRuntime(ctx context.Context, file stagedProduct, kind string) (bool, error) {
	if file.artifact != nil {
		if err := file.artifact.Materialize(ctx, file.source); err != nil {
			return false, err
		}
	}
	if kind != "staticlib" {
		image, err := macho.Open(file.source)
		if err != nil {
			return false, err
		}
		defer image.Close()
		libraries, err := image.ImportedLibraries()
		return slices.Contains(libraries, objcRuntimeInstallName), err
	}
	required := errors.New("Objective-C runtime required")
	err := walkNativeArchive(file.source, func(_ string, object io.ReaderAt) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		image, err := macho.NewFile(object)
		if err != nil {
			return err
		}
		if image.Symtab != nil && slices.ContainsFunc(image.Symtab.Syms, func(symbol macho.Symbol) bool {
			const external, kindMask = 0x01, 0x0e
			return symbol.Type&(external|kindMask) == external && symbol.Value == 0 && objcRuntimeSymbol(symbol.Name)
		}) {
			return required
		}
		return nil
	})
	if errors.Is(err, required) {
		return true, nil
	}
	return false, err
}
