package model

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Generator declares a target-local transformation over portable file paths.
type Generator struct {
	Name      string            `toml:"name"`
	Kind      string            `toml:"kind"`
	Inputs    []string          `toml:"inputs"`
	Outputs   []string          `toml:"outputs"`
	DependsOn []string          `toml:"depends-on,omitempty"`
	Public    bool              `toml:"public,omitempty"`
	Symbol    string            `toml:"symbol,omitempty"`
	Variables map[string]string `toml:"variables,omitempty"`
	Module    string            `toml:"module,omitempty"`
	Tool      string            `toml:"tool,omitempty"`
	Args      []string          `toml:"args,omitempty"`
}

var generatorIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// GeneratorArgument recognizes whole-argument references to declared files.
func GeneratorArgument(arg string) (kind, name string, reference bool) {
	if !strings.HasPrefix(arg, "${") || !strings.HasSuffix(arg, "}") {
		return "", "", false
	}
	kind, name, ok := strings.Cut(arg[2:len(arg)-1], ":")
	return kind, name, ok && (kind == "input" || kind == "output") && validateGeneratedPath(name) == nil
}

func GeneratedHeader(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inc", ".inl":
		return true
	}
	return false
}

func GeneratedSource(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".cp", ".m", ".mm", ".s", ".cppm", ".ixx", ".mpp":
		return true
	}
	return false
}

// OrderGenerators returns producers before their dependents. Manifest order
// breaks ties between independent declarations.
func OrderGenerators(generators []Generator) ([]Generator, error) {
	byName := make(map[string]Generator, len(generators))
	for _, generator := range generators {
		if _, duplicate := byName[generator.Name]; duplicate || !ValidName(generator.Name) {
			return nil, fmt.Errorf("invalid or repeated generator name %q", generator.Name)
		}
		byName[generator.Name] = generator
	}
	state := make(map[string]uint8, len(generators))
	ordered := make([]Generator, 0, len(generators))
	var visit func(string) error
	visit = func(name string) error {
		generator, exists := byName[name]
		if !exists {
			return fmt.Errorf("unknown generator %q", name)
		}
		switch state[name] {
		case 1:
			return fmt.Errorf("generator dependency cycle at %q", name)
		case 2:
			return nil
		}
		state[name] = 1
		for _, dependency := range generator.DependsOn {
			if err := visit(dependency); err != nil {
				return fmt.Errorf("generator %q depends on %q: %w", name, dependency, err)
			}
		}
		state[name] = 2
		ordered = append(ordered, generator)
		return nil
	}
	for _, generator := range generators {
		if err := visit(generator.Name); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

type generatorPath struct{ name, owner string }

func validateGenerators(target Target) error {
	if len(target.Generate) == 0 {
		return nil
	}
	if _, err := OrderGenerators(target.Generate); err != nil {
		return err
	}
	outputs := make(map[string]generatorPath)
	directories := make(map[string]string)
	paths := make(map[string]bool)
	for name := range target.PublicHeaderMap {
		paths[strings.ToLower(name)] = true
	}
	for _, config := range target.Configure {
		paths[strings.ToLower(config.Header)] = true
	}
	for _, generator := range target.Generate {
		if err := validateGenerator(generator); err != nil {
			return fmt.Errorf("generate.%s: %w", generator.Name, err)
		}
		for _, output := range generator.Outputs {
			key := strings.ToLower(output)
			if _, found := outputs[key]; found || paths[key] {
				return fmt.Errorf("generate.%s: output %q conflicts with another generated file", generator.Name, output)
			}
			if directory := directories[key]; directory != "" {
				return fmt.Errorf("generate.%s: output %q conflicts with generated directory %q", generator.Name, output, directory)
			}
			for dir := path.Dir(output); dir != "."; dir = path.Dir(dir) {
				key := strings.ToLower(dir)
				if file, found := outputs[key]; found {
					return fmt.Errorf("generate.%s: output %q has another generated file %q as a parent", generator.Name, output, file.name)
				}
				if previous := directories[key]; previous != "" && previous != dir {
					return fmt.Errorf("generate.%s: generated directory %q conflicts with %q", generator.Name, dir, previous)
				}
				directories[key] = dir
			}
			outputs[key] = generatorPath{name: output, owner: generator.Name}
		}
	}
	for _, generator := range target.Generate {
		for _, input := range generator.Inputs {
			if output, found := outputs[strings.ToLower(input)]; found &&
				(input != output.name || !slices.Contains(generator.DependsOn, output.owner)) {
				return fmt.Errorf("generate.%s: input %q must name the exact %q output and declare depends-on = [%q]", generator.Name, input, output.name, output.owner)
			}
		}
	}
	return nil
}

func validateGenerator(g Generator) error {
	if len(g.Outputs) == 0 {
		return fmt.Errorf("outputs must declare at least one file")
	}
	if err := validateNames(g.DependsOn); err != nil {
		return fmt.Errorf("depends-on: %w", err)
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"inputs", g.Inputs}, {"outputs", g.Outputs}} {
		seen := make(map[string]bool, len(group.paths))
		for _, name := range group.paths {
			if err := validateGeneratedPath(name); err != nil {
				return fmt.Errorf("%s: %w", group.name, err)
			}
			key := strings.ToLower(name)
			if seen[key] {
				return fmt.Errorf("%s: repeated path %q", group.name, name)
			}
			seen[key] = true
		}
	}
	for _, output := range g.Outputs {
		if g.Public && !GeneratedHeader(output) {
			return fmt.Errorf("public outputs must be headers, got %q", output)
		}
	}
	if g.Kind != "embed" && g.Symbol != "" || g.Kind != "template" && g.Variables != nil ||
		g.Kind != "wasi" && g.Module != "" || g.Kind != "wasi" && g.Kind != "tool" && (g.Tool != "" || g.Args != nil) {
		return fmt.Errorf("generator contains fields for a different kind")
	}
	switch g.Kind {
	case "embed", "template":
		if len(g.Inputs) != 1 || len(g.Outputs) != 1 {
			return fmt.Errorf("%s requires exactly one input and one output", g.Kind)
		}
		if g.Kind == "embed" && (!generatorIdentifier.MatchString(g.Symbol) || !GeneratedHeader(g.Outputs[0])) {
			return fmt.Errorf("embed requires a C identifier symbol and a header output")
		}
		for _, key := range sortedKeys(g.Variables) {
			if !generatorIdentifier.MatchString(key) || strings.ContainsRune(g.Variables[key], 0) ||
				slices.Contains([]string{"PACKAGE_NAME", "PACKAGE_VERSION", "TARGET", "PROFILE"}, key) {
				return fmt.Errorf("invalid or reserved template variable %q", key)
			}
		}
	case "wasi":
		if validateGeneratedPath(g.Module) != nil || strings.ToLower(path.Ext(g.Module)) != ".wasm" || g.Tool != "" && !ValidName(g.Tool) {
			return fmt.Errorf("wasi requires a portable .wasm module and an optional build dependency alias as tool")
		}
	case "tool":
		alias, bin, ok := strings.Cut(g.Tool, "/")
		if !ok || !ValidName(alias) || !ValidName(bin) {
			return fmt.Errorf("tool requires a build-dependency alias and binary target as alias/target")
		}
	default:
		return fmt.Errorf("unsupported generator kind %q", g.Kind)
	}
	for _, arg := range g.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("args must not contain NUL or a newline")
		}
		if !strings.Contains(arg, "${") {
			continue
		}
		kind, name, ref := GeneratorArgument(arg)
		if !ref || kind == "input" && !slices.Contains(g.Inputs, name) || kind == "output" && !slices.Contains(g.Outputs, name) {
			return fmt.Errorf("invalid or undeclared file argument %q", arg)
		}
	}
	return nil
}
