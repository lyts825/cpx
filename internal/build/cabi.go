package build

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
)

type cABIPlan struct {
	header, key string
	exports     []string
	release     map[string]string
}

func cABIConflict(u *unit, format string, args ...any) error {
	return fmt.Errorf("RUNTIME_ABI_CONFLICT: %s: %s", u.key, fmt.Sprintf(format, args...))
}

func planCABI(u *unit, contract *model.CABIContract) (*cABIPlan, error) {
	root, err := os.OpenRoot(u.dir)
	if err != nil {
		return nil, cABIConflict(u, "open C ABI source: %v", err)
	}
	defer root.Close()
	info, err := root.Stat(filepath.FromSlash(contract.Header))
	if err != nil || !info.Mode().IsRegular() {
		return nil, cABIConflict(u, "public C ABI header %q is not a regular file in the package", contract.Header)
	}
	if err := checkCABIClosure(u, u, make(map[*unit]bool)); err != nil {
		return nil, err
	}
	canonical := *contract
	canonical.Exports = slices.Clone(contract.Exports)
	slices.Sort(canonical.Exports)
	value, _ := json.Marshal(canonical)
	return &cABIPlan{filepath.Join(u.dir, filepath.FromSlash(contract.Header)), digest(string(value)), canonical.Exports, canonical.Release}, nil
}

func checkCABIClosure(owner, current *unit, seen map[*unit]bool) error {
	if seen[current] {
		return nil
	}
	seen[current] = true
	if current != owner && current.kind == "sharedlib" && current.cABI == nil {
		return cABIConflict(owner, "C ABI library depends on %s without a verified C ABI declaration", current.key)
	}
	for _, source := range current.sources {
		if sourceLanguage(source) != "c" {
			return cABIConflict(owner, "C ABI requires C implementations; %s uses %q", current.key, filepath.Base(source))
		}
	}
	for _, source := range current.synthesis {
		if source.Language != "c" {
			return cABIConflict(owner, "C ABI requires C implementations; %s synthesizes %q as %s", current.key, source.Name, source.Language)
		}
	}
	for _, dependency := range current.dependencies {
		if err := checkCABIClosure(owner, dependency.unit, seen); err != nil {
			return err
		}
	}
	return nil
}

func (b executor) bindCABIAction(a *actioncache.Action, u *unit) string {
	a.Settings = append(a.Settings,
		actioncache.Setting{Name: "c-abi.check", Value: "v2"},
		actioncache.Setting{Name: "c-abi.contract-sha256", Value: u.cABI.key},
		actioncache.Setting{Name: "c-abi.exports", Value: strings.Join(u.cABI.exports, ", ")},
	)
	a.Inputs = append(a.Inputs, actioncache.Input{Path: u.cABI.header, Kind: "c-abi-header"})
	a.StagingRoot = b.stage
	roots := []string{u.dir}
	for _, inputs := range []compilationInterface{cABIPublicInterface(u), u.compilerInterface()} {
		roots = append(roots, inputs.local...)
		roots = append(roots, inputs.system...)
	}
	a.SearchRoots = unique(roots)
	contents := u.cABI.source()
	witnessRoot := filepath.Join(b.stage, "c-abi", digest(u.output)[:24])
	witness := filepath.Join(witnessRoot, "witness.c")
	checksum := digest(contents)
	// The stage is private to this build. The generated source is fully
	// determined by the contract and can be authenticated without rewriting it
	// during a cache hit.
	a.ImmutableRoots = append(b.compileRoots(u), actioncache.ImmutableRoot{
		Path: witnessRoot, Digest: checksum, LogicalPath: actioncache.StagingPath + "/c-abi/" + checksum,
	})
	a.Args = append(a.Args, "cpx-c-abi-public")
	a.Args = append(a.Args, b.cABICompilerArgs(u, false)...)
	a.Args = append(a.Args, "cpx-c-abi-producer")
	a.Args = append(a.Args, b.cABICompilerArgs(u, true)...)
	a.Scan = func(ctx context.Context, depfile string) error {
		if err := b.readCABIHeader(ctx, u, witness, false, depfile, io.Discard); err != nil || !cABIProducerDiffers(u) {
			return err
		}
		return mergeCABIProducerReads(depfile, func(producer string) error {
			return b.readCABIHeader(ctx, u, witness, true, producer, io.Discard)
		})
	}
	return witness
}

func cABIPublicInterface(u *unit) compilationInterface {
	var inputs compilationInterface
	seen := make(map[*unit]bool)
	var visit func(*unit)
	visit = func(current *unit) {
		if seen[current] {
			return
		}
		seen[current] = true
		dirs := current.publicHeaderDirs()
		if dir := current.publicGeneratedDir(); dir != "" {
			dirs = append([]string{dir}, dirs...)
		}
		if current == u {
			inputs.local = append(inputs.local, dirs...)
		} else {
			inputs.system = append(inputs.system, dirs...)
		}
		inputs.defines = append(inputs.defines, current.publicDefines...)
		for _, dep := range current.dependencies {
			if dep.public {
				visit(dep.unit)
			}
		}
	}
	visit(u)
	return inputs.unique()
}

func (b executor) cABICompilerArgs(u *unit, producer bool) []string {
	args := append(slices.Clone(b.opt.Tools.CCArgs), "-x", "c", "-std=c17", "-pedantic-errors",
		"-Werror=strict-prototypes", "-include", u.cABI.header)
	if zigToolchain(b.opt.Tools) {
		args = append(args, "-fno-sanitize=all")
	}
	args = append(args, u.frameworkFlags...)
	inputs := cABIPublicInterface(u)
	if producer {
		inputs = u.compilerInterface()
	}
	args = inputs.includeFlags(args)
	for _, define := range inputs.defines {
		args = append(args, "-D"+define)
	}
	return args
}

func (b executor) readCABIHeader(ctx context.Context, u *unit, witness string, producer bool, depfile string, output io.Writer) error {
	contract := u.cABI
	if _, err := os.Stat(witness); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(witness), 0o700); err != nil {
			return err
		}
		if err := platform.AtomicWrite(witness, 0o600, func(out io.Writer) error {
			_, err := io.WriteString(out, contract.source())
			return err
		}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	args := b.cABICompilerArgs(u, producer)
	if depfile != "" {
		args = append(args, "-MD", "-MF", depfile, "-MT", "cpx-c-abi")
	}
	ast := []string{"-fsyntax-only", "-Xclang", "-ast-dump=json", "-Xclang", "-ast-dump-filter", "-Xclang", contract.prefix()}
	if output == io.Discard {
		args = append(args, "-E", "-Wsystem-headers", "-Werror=date-time")
	} else if zigToolchain(b.opt.Tools) {
		// Zig supplies the selected sysroot and writes the dependency file.
		// Its C driver expects a compiled artifact from the AST dump, so
		// run the frontend directly on the target-preprocessed source.
		preprocessed := filepath.Join(b.stage, "c-abi", filepath.Base(filepath.Dir(witness))+".i")
		if err := b.command(ctx, u.dir, b.opt.Tools.CC, append(args, "-E", "-o", preprocessed, witness)); err != nil {
			return cABIHeaderError(ctx, u, err)
		}
		args = append([]string{"clang", "--target=" + zigClangTarget(b.opt.Tools), "-x", "cpp-output", "-std=c17",
			"-pedantic-errors", "-Wno-gnu-line-marker", "-Werror=strict-prototypes"}, ast...)
		witness = preprocessed
	} else {
		args = append(args, ast...)
	}
	if err := b.commandOutput(ctx, u.dir, b.opt.Tools.CC, append(args, witness), output); err != nil {
		return cABIHeaderError(ctx, u, err)
	}
	return nil
}

func cABIHeaderError(ctx context.Context, u *unit, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return cABIConflict(u, "C header %q: %v", u.cABI.header, err)
}

func (p *cABIPlan) prefix() string { return "cpx_cabi_witness_" + p.key[:12] + "_" }

func (p *cABIPlan) source() string {
	var source strings.Builder
	prefix := p.prefix()
	for i, name := range p.exports {
		fmt.Fprintf(&source, "#ifdef %s\n#error C ABI export %s is a macro\n#endif\n", name, name)
		fmt.Fprintf(&source, "_Static_assert(__builtin_types_compatible_p(__typeof__(&(%s)), __typeof__(1 ? (%s) : (%s))), \"export %s must be a function\");\n", name, name, name, name)
		fmt.Fprintf(&source, "typedef __typeof__(%s) %s%d;\n", name, prefix, i)
	}
	return source.String()
}

func (b executor) checkCABIHeader(ctx context.Context, u *unit, witness, depfile string) error {
	var output bytes.Buffer
	if err := b.readCABIHeader(ctx, u, witness, false, depfile, &output); err != nil {
		return err
	}
	public, err := u.cABI.signatures(&output)
	if err != nil {
		return cABIConflict(u, "%v", err)
	}
	if cABIProducerDiffers(u) {
		output.Reset()
		if err := mergeCABIProducerReads(depfile, func(producer string) error {
			return b.readCABIHeader(ctx, u, witness, true, producer, &output)
		}); err != nil {
			return err
		}
		producer, err := u.cABI.signatures(&output)
		if err != nil {
			return cABIConflict(u, "%v", err)
		}
		for _, name := range u.cABI.exports {
			if !slices.Equal(producer[name], public[name]) {
				return cABIConflict(u, "public and implementation headers give %q different C signatures", name)
			}
		}
	}
	return nil
}

func cABIProducerDiffers(u *unit) bool {
	public, producer := cABIPublicInterface(u), u.compilerInterface()
	return !slices.Equal(public.local, producer.local) || !slices.Equal(public.system, producer.system) ||
		!slices.Equal(public.defines, producer.defines)
}

func mergeCABIProducerReads(depfile string, read func(string) error) error {
	if depfile == "" {
		return read("")
	}
	producer := depfile + ".producer"
	defer os.Remove(producer)
	if err := read(producer); err != nil {
		return err
	}
	publicReads, err := os.ReadFile(depfile)
	if err != nil {
		return err
	}
	producerReads, err := os.ReadFile(producer)
	if err != nil {
		return err
	}
	reads, found := bytes.CutPrefix(producerReads, []byte("cpx-c-abi:"))
	if !found {
		return fmt.Errorf("invalid C ABI implementation depfile")
	}
	// Retain the compiler's escaped paths in a single dependency rule.
	combined := append(bytes.TrimRight(publicReads, "\r\n"), ' ')
	combined = append(combined, reads...)
	return os.WriteFile(depfile, combined, 0o600)
}

type abiAST struct {
	Kind, Name, CC, Qualifiers string
	Variadic                   bool
	Type                       struct{ QualType string }
	Inner                      []abiAST
}

func (p *cABIPlan) signatures(source io.Reader) (map[string][]string, error) {
	declarations := make(map[string]abiAST, len(p.exports))
	decoder := json.NewDecoder(source)
	for decoder.More() {
		var node abiAST
		if err := decoder.Decode(&node); err != nil {
			return nil, fmt.Errorf("read C header witness: %w", err)
		}
		declarations[node.Name] = node
	}
	result := make(map[string][]string, len(p.exports))
	for i, name := range p.exports {
		node := declarations[fmt.Sprintf("%s%d", p.prefix(), i)].unwrap()
		if node.Kind != "FunctionProtoType" || node.CC != "cdecl" || node.Variadic || len(node.Inner) == 0 {
			return nil, fmt.Errorf("export %q needs a nonvariadic C function prototype with the default calling convention", name)
		}
		for _, argument := range node.Inner {
			typ, ok := argument.valueType(false)
			if !ok {
				return nil, fmt.Errorf("export %q uses unsupported C ABI type %q; use C scalars, buffers or opaque handles", name, argument.Type.QualType)
			}
			result[name] = append(result[name], typ)
		}
	}
	for _, allocate := range p.exports {
		release, found := p.release[allocate]
		if !found {
			continue
		}
		produces, consumes := result[allocate][0], result[release]
		if !strings.HasPrefix(produces, "*") || len(consumes) != 2 || consumes[0] != "void" || consumes[1] != produces {
			return nil, fmt.Errorf("release %q must take the pointer returned by %q as its only argument and return void", release, allocate)
		}
	}
	return result, nil
}

func (n abiAST) unwrap() abiAST {
	for len(n.Inner) != 0 {
		switch n.Kind {
		case "TypedefDecl", "TypedefType", "TypeOfExprType", "ElaboratedType", "ParenType", "DecayedType", "AdjustedType":
			n = n.Inner[len(n.Inner)-1]
		default:
			return n
		}
	}
	return n
}

func (n abiAST) valueType(indirect bool) (string, bool) {
	n = n.unwrap()
	switch n.Kind {
	case "BuiltinType", "EnumType":
		return n.Type.QualType, true
	case "RecordType":
		return n.Type.QualType, indirect
	case "PointerType":
		if len(n.Inner) == 1 {
			child, ok := n.Inner[0].valueType(true)
			return "*" + child, ok
		}
	case "QualType":
		if len(n.Inner) == 1 {
			child, ok := n.Inner[0].valueType(indirect)
			return n.Qualifiers + " " + child, ok
		}
	}
	return "", false
}
