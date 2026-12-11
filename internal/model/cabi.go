package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// CABIContract describes the published functions and handling of owned handles.
type CABIContract struct {
	Header    string            `toml:"header"`
	Exports   []string          `toml:"exports"`
	Ownership string            `toml:"ownership"`
	Release   map[string]string `toml:"release"`
}

var cSymbol = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateCABI checks the package declaration before selecting a runtime.
func ValidateCABI(abi string, target Target) error {
	contract := target.CABI
	if contract == nil {
		return nil
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: targets.%s.c-abi: %s", target.Name, fmt.Sprintf(format, args...))
	}
	if abi != "c" || target.Kind != "sharedlib" && target.Kind != "lib" {
		return fail("requires package.abi or port.abi = %q and a sharedlib or lib target", "c")
	}
	header := contract.Header
	if err := validatePaths("header", []string{header}, false); err != nil {
		return fail("%v", err)
	}
	if path.Clean(header) != header || path.Ext(header) != ".h" || strings.ContainsAny(header, "\r\n") {
		return fail("header %q must name one portable .h file", header)
	}
	public := false
	for _, dir := range target.PublicHeaders {
		dir = path.Clean(dir)
		public = public || dir == "." || strings.HasPrefix(header, dir+"/")
	}
	for _, mapped := range target.PublicHeaderMap {
		public = public || mapped == header
	}
	if !public {
		return fail("header %q must be in public-headers", header)
	}
	if len(contract.Exports) == 0 {
		return fail("exports must list the public C function names")
	}
	exports := make(map[string]bool, len(contract.Exports))
	for _, name := range contract.Exports {
		if !cSymbol.MatchString(name) || exports[name] {
			return fail("invalid or repeated export %q", name)
		}
		exports[name] = true
	}
	switch contract.Ownership {
	case "borrowed":
		if len(contract.Release) != 0 {
			return fail("borrowed ownership cannot declare release functions")
		}
	case "paired":
		if len(contract.Release) == 0 {
			return fail("paired ownership requires at least one allocation/release pair")
		}
		for _, allocate := range sortedKeys(contract.Release) {
			release := contract.Release[allocate]
			if allocate == release || !exports[allocate] || !exports[release] {
				return fail("allocation %q and release %q must be distinct exported functions", allocate, release)
			}
		}
	default:
		return fail("ownership must be borrowed or paired")
	}
	return nil
}
