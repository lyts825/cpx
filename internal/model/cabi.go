package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// CABIContract 描述对外的 C 头文件、导出函数和句柄归属。
// Release 按分配函数名查找配套释放函数。
type CABIContract struct {
	Header    string            `toml:"header"`
	Exports   []string          `toml:"exports"`
	Ownership string            `toml:"ownership"`
	Release   map[string]string `toml:"release"`
}

// cSymbol 限制 C 接口的符号名只能使用可直接写入声明的标识符，首字符不能是数字。
var cSymbol = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateCABI 在选取运行库前校验 C 接口声明，确认头文件公开、导出名唯一且所有权约定完整。
// 此处只检查声明，实际导出符号由构建阶段核对。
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
	// 借用的句柄不交给消费方释放。成对管理时，分配和释放必须指向两个不同的公开函数。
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
