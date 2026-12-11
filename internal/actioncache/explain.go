package actioncache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"cpx/internal/platform"
)

type diagnosticAction struct {
	Key       string
	Discovery string
	Hit       bool
	Scanned   bool
	Reason    string
	Evidence  evidence
}

type diagnosticRecord struct {
	Workspace  string
	Package    string
	Name       string
	Kind       string
	TargetName string `json:",omitempty"`
	diagnosticConfiguration
	Current  diagnosticAction
	Previous diagnosticAction
}

type diagnosticConfiguration struct {
	Target  string `json:",omitempty"`
	Profile string `json:",omitempty"`
}

func (r diagnosticRecord) identity() string {
	fields := []string{pathID(r.Workspace), r.Package, r.Kind, r.Name}
	if r.diagnosticConfiguration == (diagnosticConfiguration{}) {
		return fingerprint("diagnostic-identity/v1", fields)
	}
	return fingerprint("diagnostic-identity/v2", append(fields, r.Target, r.Profile))
}

func (s store) diagnostics(workspace string) string {
	dir := filepath.Join(s.dir, "diagnostics", "actions")
	if workspace == "" {
		return dir
	}
	return filepath.Join(dir, digestName(fingerprint("workspace/v1", pathID(workspace))))
}

func (s store) record(a Action, result Result, value evidence) error {
	record := diagnosticRecord{Workspace: a.Workspace, Package: a.Package, Name: a.Name, Kind: a.Kind, TargetName: a.TargetName,
		diagnosticConfiguration: diagnosticConfiguration{Target: a.Target, Profile: a.Profile}}
	id := record.identity()
	path := filepath.Join(s.diagnostics(a.Workspace), digestName(id)+".json")
	if result.Key == "" {
		value.Base = declaredBase(a)
		for _, root := range a.SearchRoots {
			value.Base.SearchRoots = append(value.Base.SearchRoots, rootInput{Path: a.logicalPath(root)})
		}
	} else {
		value.Base.Features = a.Features
	}
	current := diagnosticAction{
		Key: result.Key, Discovery: result.declaredKey, Hit: result.Hit, Scanned: result.Scanned,
		Reason: result.Reason, Evidence: value,
	}
	if previous, ok := loadMatchingDiagnostic(path, record); ok && previous.Workspace == a.Workspace && previous.TargetName == record.TargetName && reflect.DeepEqual(previous.Current, current) {
		return nil
	}
	release, err := s.lock(context.Background(), id)
	if err != nil {
		return err
	}
	defer release()
	record.Current = current
	if previous, ok := loadMatchingDiagnostic(path, record); ok {
		if previous.Workspace == a.Workspace && previous.TargetName == record.TargetName && reflect.DeepEqual(previous.Current, current) {
			return nil
		}
		record.Previous = previous.Previous
		if previous.Current.present() && !previous.Current.sameInputs(current) {
			record.Previous = previous.Current
		}
	} else if record.diagnosticConfiguration != (diagnosticConfiguration{}) {
		legacy := record
		legacy.diagnosticConfiguration = diagnosticConfiguration{}
		oldPath := filepath.Join(s.diagnostics(a.Workspace), digestName(legacy.identity())+".json")
		if previous, ok := loadMatchingDiagnostic(oldPath, legacy); ok {
			for _, candidate := range []diagnosticAction{previous.Current, previous.Previous} {
				if legacyConfiguration(candidate) == record.diagnosticConfiguration && validDigest(candidate.Key) && candidate.Key != result.Key {
					record.Previous = candidate
					break
				}
			}
		}
	}
	return writeJSON(path, record)
}

func (a diagnosticAction) present() bool {
	return validDigest(a.Key) || a.Reason != "" && a.Evidence.Base.Kind != ""
}

func (a diagnosticAction) sameInputs(b diagnosticAction) bool {
	if a.Key != "" || b.Key != "" {
		return a.Key == b.Key
	}
	return reflect.DeepEqual(a.Evidence, b.Evidence)
}

func loadMatchingDiagnostic(path string, expected diagnosticRecord) (diagnosticRecord, bool) {
	var record diagnosticRecord
	ok := readJSON(path, &record) && pathID(record.Workspace) == pathID(expected.Workspace) && record.Package == expected.Package &&
		record.Name == expected.Name && record.Kind == expected.Kind && record.diagnosticConfiguration == expected.diagnosticConfiguration
	return record, ok
}

// legacyConfiguration recovers the old native command's target and profile.
// Probes identify only their target because they have no canonical output path.
func legacyConfiguration(candidate diagnosticAction) diagnosticConfiguration {
	args := candidate.Evidence.Base.Args
	for i, arg := range args {
		if arg != "-o" && arg != "rcsD" || i+1 == len(args) {
			continue
		}
		output, ok := strings.CutPrefix(args[i+1], "\x00"+WorkspacePath+"/.cpx/work/actions/")
		if ok {
			target, rest, _ := strings.Cut(output, "/")
			profile, _, _ := strings.Cut(rest, "/")
			if target != "" && profile != "" {
				return diagnosticConfiguration{Target: target, Profile: profile}
			}
		}
	}
	tool := candidate.Evidence.Base.ToolID
	if i := strings.LastIndexByte(tool, '/'); i >= 0 {
		tool = tool[:i]
		if i := strings.LastIndexByte(tool, '/'); i >= 0 {
			switch target := tool[i+1:]; target {
			case platform.WindowsTarget, platform.LinuxTarget, platform.MacOSTarget:
				return diagnosticConfiguration{Target: target}
			}
		}
	}
	return diagnosticConfiguration{}
}

// Explain compares the last two distinct verified inputs for each action of a
// package or target in the named workspace. Diagnostics do not authorize cache restores.
func Explain(cacheDir, workspace, name string) (string, error) {
	return ExplainFiltered(cacheDir, workspace, name, "", "")
}

// ExplainFiltered restricts the comparison to any supplied target and profile.
func ExplainFiltered(cacheDir, workspace, name, target, profile string) (string, error) {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	s := store{cacheDir}
	dir := s.diagnostics(abs)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var records []diagnosticRecord
	var legacy []diagnosticRecord
	identities := make(map[string]bool)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		var record diagnosticRecord
		if !entry.Type().IsRegular() || !isMappingName(entry.Name()) ||
			!readJSON(path, &record) || pathID(record.Workspace) != pathID(abs) || !s.validDiagnostic(path, record) {
			continue
		}
		if record.diagnosticConfiguration == (diagnosticConfiguration{}) {
			legacy = append(legacy, record)
			continue
		}
		identities[record.identity()] = true
		records = append(records, record)
	}
	for _, record := range legacy {
		record.diagnosticConfiguration = legacyConfiguration(record.Current)
		priorConfig := legacyConfiguration(record.Previous)
		if priorConfig != record.diagnosticConfiguration {
			prior := record
			prior.diagnosticConfiguration = priorConfig
			prior.Current, prior.Previous = record.Previous, diagnosticAction{}
			if priorConfig != (diagnosticConfiguration{}) && !identities[prior.identity()] {
				records = append(records, prior)
			}
			record.Previous = diagnosticAction{}
		}
		if !identities[record.identity()] {
			records = append(records, record)
		}
	}
	records = matchingRecords(records, name)
	records = slices.DeleteFunc(records, func(r diagnosticRecord) bool {
		return target != "" && r.Target != target || profile != "" && r.Profile != profile
	})
	if len(records) == 0 {
		if target != "" || profile != "" {
			return fmt.Sprintf("No cached action candidates for %s in workspace %s (cache %s, target %q, profile %q).\n", name, abs, cacheDir, target, profile), nil
		}
		return fmt.Sprintf("No cached action candidates for %s in workspace %s (cache %s).\n", name, abs, cacheDir), nil
	}
	slices.SortFunc(records, func(a, b diagnosticRecord) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		if n := strings.Compare(a.Target, b.Target); n != 0 {
			return n
		}
		return strings.Compare(a.Profile, b.Profile)
	})
	var out strings.Builder
	for _, record := range records {
		fmt.Fprintf(&out, "%s %s", record.Kind, record.Name)
		if record.diagnosticConfiguration != (diagnosticConfiguration{}) {
			profile := record.Profile
			if profile == "" {
				profile = "unknown profile"
			}
			fmt.Fprintf(&out, " [%s / %s]", record.Target, profile)
		}
		fmt.Fprintln(&out)
		current, prior := record.Current, record.Previous
		if features := current.Evidence.Base.Features; len(features) > 0 {
			fmt.Fprintf(&out, "  Enabled build features: %s\n", strings.Join(features, ", "))
		}
		if current.Key == "" {
			fmt.Fprintf(&out, "  Cache disabled (%s)\n", current.Reason)
		} else {
			operation := "executed"
			if current.Hit {
				operation = "restored"
			}
			if current.Scanned {
				operation += " after dependency scan"
			}
			fmt.Fprintf(&out, "  %s %s\n", operation, current.Key)
		}
		if !prior.present() {
			for _, setting := range current.Evidence.Base.Settings {
				fmt.Fprintf(&out, "  %s = %q\n", setting.Name, setting.Value)
			}
			fmt.Fprintln(&out, "  No distinct prior candidate")
			continue
		}
		for _, setting := range current.Evidence.Base.Settings {
			if component, ok := strings.CutPrefix(setting.Name, PrebuiltDependencySetting); ok {
				fmt.Fprintf(&out, "  Prebuilt %s from SDK %s\n", component, setting.Value)
			}
		}
		if current.Key == "" || prior.Key == "" {
			fmt.Fprintln(&out, "  Comparing declared settings without resolved dependencies")
			describeChanges(&out, declaredEvidence(prior.Evidence), declaredEvidence(current.Evidence))
		} else {
			describeChanges(&out, prior.Evidence, current.Evidence)
		}
	}
	return out.String(), nil
}

func declaredEvidence(value evidence) evidence {
	value.Base.Inputs = nil
	value.Reads = nil
	value.Base.SearchRoots = slices.Clone(value.Base.SearchRoots)
	for i := range value.Base.SearchRoots {
		value.Base.SearchRoots[i].Digest = ""
	}
	return value
}

func matchingRecords(records []diagnosticRecord, name string) []diagnosticRecord {
	var selected []diagnosticRecord
	for _, record := range records {
		if record.Package == name {
			selected = append(selected, record)
		}
	}
	if len(selected) > 0 {
		return selected
	}

	pkg, target, qualified := strings.Cut(name, "/")
	if !qualified {
		pkg, target = "", name
	}
	// The native builder groups action names under the unit key. The
	// final link or archive ends in the target name, while the compile
	// actions end in a full source path.
	units := make(map[string][]string)
	for _, record := range records {
		if pkg != "" && pkg != record.Package {
			continue
		}
		name := record.Name
		if strings.HasPrefix(record.Kind, "configure-") {
			if i := strings.LastIndex(name, "/"+target+"/"+target+"/"); i >= 0 {
				end := i + 2 + len(target)
				units[record.Package] = append(units[record.Package], name[:end])
				continue
			}
			if i := strings.LastIndexByte(name, '/'); i >= 0 {
				name = name[:i]
			}
		} else if record.Kind != "link" && record.Kind != "archive" {
			continue
		}
		if i := strings.LastIndexByte(name, '/'); i >= 0 && name[i+1:] == target {
			units[record.Package] = append(units[record.Package], name[:i+1])
		}
	}
	for _, record := range records {
		if pkg != "" && pkg != record.Package {
			continue
		}
		if record.TargetName != "" {
			if record.TargetName == target {
				selected = append(selected, record)
			}
		} else if slices.ContainsFunc(units[record.Package], func(unit string) bool {
			return strings.HasPrefix(record.Name, unit)
		}) {
			selected = append(selected, record)
		}
	}
	if len(selected) == 0 {
		for _, record := range records {
			for _, setting := range record.Current.Evidence.Base.Settings {
				component, ok := strings.CutPrefix(setting.Name, PrebuiltDependencySetting)
				if !ok {
					continue
				}
				pkg, target, _ := strings.Cut(component, "/")
				if name == component || name == pkg || name == target {
					selected = append(selected, record)
					break
				}
			}
		}
	}
	return selected
}

func describeChanges(out *strings.Builder, prior, current evidence) {
	a, b := prior.Base, current.Base
	if a.ToolID != b.ToolID {
		fmt.Fprintf(out, "  Toolchain digest changed: %s → %s\n", a.ToolID, b.ToolID)
	}
	if a.Directory != b.Directory {
		fmt.Fprintf(out, "  Working directory changed: %s → %s\n", a.Directory, b.Directory)
	}
	if !slices.Equal(a.Args, b.Args) {
		fmt.Fprintln(out, "  Effective arguments changed")
		describeArguments(out, a.Args, b.Args)
	}
	if !slices.Equal(a.Features, b.Features) {
		fmt.Fprintf(out, "  Enabled build features changed: %q → %q\n", a.Features, b.Features)
	}
	if !slices.Equal(a.Settings, b.Settings) {
		describeSettings(out, a.Settings, b.Settings)
	}
	if !slices.Equal(a.Environment, b.Environment) {
		fmt.Fprintln(out, "  Effective environment changed")
		describeEnvironment(out, a.Environment, b.Environment)
	}
	if !slices.Equal(a.ImmutableRoots, b.ImmutableRoots) {
		fmt.Fprintln(out, "  Immutable toolchain or sysroot trees changed")
		describeRoots(out, "immutable root", a.ImmutableRoots, b.ImmutableRoots)
	}
	if !slices.Equal(a.SearchRoots, b.SearchRoots) {
		fmt.Fprintln(out, "  Ordered include search roots or directory entries changed")
		describeRoots(out, "search root", a.SearchRoots, b.SearchRoots)
	}
	if !slices.Equal(a.OutputNames, b.OutputNames) {
		fmt.Fprintln(out, "  Declared output names changed")
	}
	describeInputs(out, a.Inputs, b.Inputs, "Ordered declared inputs changed")
	describeInputs(out, prior.Reads, current.Reads, "Resolved compiler dependencies changed")
}

func describeSettings(out *strings.Builder, prior, current []Setting) {
	before, after := make(map[string][]string), make(map[string][]string)
	for _, setting := range prior {
		before[setting.Name] = append(before[setting.Name], setting.Value)
	}
	for _, setting := range current {
		after[setting.Name] = append(after[setting.Name], setting.Value)
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		switch old, now := before[name], after[name]; {
		case now == nil:
			fmt.Fprintf(out, "  Removed setting %s: %q\n", name, old)
		case !slices.Equal(old, now):
			fmt.Fprintf(out, "  Changed setting %s: %q → %q\n", name, old, now)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if before[name] == nil {
			fmt.Fprintf(out, "  Added setting %s: %q\n", name, after[name])
		}
	}
}

func describeArguments(out *strings.Builder, prior, current []string) {
	first := 0
	for first < len(prior) && first < len(current) && prior[first] == current[first] {
		first++
	}
	a, b := prior[first:], current[first:]
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	const maxComparisons = 1 << 20
	if len(a) == 0 || len(b) == 0 || len(a) > maxComparisons/len(b) {
		describeArgumentRun(out, first, first, a, b)
		return
	}

	// Keep unchanged arguments as anchors so an insertion does not report
	// each following argument as changed. Bound the table for large links.
	width := len(b) + 1
	matches := make([]int, (len(a)+1)*width)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				matches[i*width+j] = 1 + matches[(i+1)*width+j+1]
			} else {
				matches[i*width+j] = max(matches[(i+1)*width+j], matches[i*width+j+1])
			}
		}
	}
	i, j, startA, startB := 0, 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			describeArgumentRun(out, first+startA, first+startB, a[startA:i], b[startB:j])
			i, j = i+1, j+1
			startA, startB = i, j
		} else if matches[(i+1)*width+j] >= matches[i*width+j+1] {
			i++
		} else {
			j++
		}
	}
	describeArgumentRun(out, first+startA, first+startB, a[startA:], b[startB:])
}

func describeArgumentRun(out *strings.Builder, oldOffset, newOffset int, prior, current []string) {
	common := min(len(prior), len(current))
	for i := range common {
		if prior[i] != current[i] {
			fmt.Fprintf(out, "    Changed argument (old #%d, new #%d): %q → %q\n",
				oldOffset+i+1, newOffset+i+1, displayValue(prior[i]), displayValue(current[i]))
		}
	}
	for i, value := range prior[common:] {
		fmt.Fprintf(out, "    Removed argument (old #%d): %q\n", oldOffset+common+i+1, displayValue(value))
	}
	for i, value := range current[common:] {
		fmt.Fprintf(out, "    Added argument (new #%d): %q\n", newOffset+common+i+1, displayValue(value))
	}
}

func describeEnvironment(out *strings.Builder, prior, current []string) {
	before, after := environmentByName(prior), environmentByName(current)
	names := make(map[string]bool, len(before)+len(after))
	for key := range before {
		names[key] = true
	}
	for key := range after {
		names[key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(names)) {
		old, had := before[key]
		now, has := after[key]
		switch {
		case !had:
			fmt.Fprintf(out, "    Added environment variable %s=%q\n", now.name, displayValue(now.value))
		case !has:
			fmt.Fprintf(out, "    Removed environment variable %s=%q\n", old.name, displayValue(old.value))
		case old != now:
			fmt.Fprintf(out, "    Changed environment variable %s: %q → %q\n", now.name, displayValue(old.value), displayValue(now.value))
		}
	}
}

type environmentValue struct {
	name, value string
}

func environmentByName(entries []string) map[string]environmentValue {
	result := make(map[string]environmentValue, len(entries))
	for _, entry := range entries {
		key, value, _ := strings.Cut(strings.TrimPrefix(entry, "="), "=")
		if strings.HasPrefix(entry, "=") {
			key = "=" + key
		}
		result[pathID(key)] = environmentValue{name: key, value: value}
	}
	return result
}

func displayValue(value string) string {
	return strings.ReplaceAll(value, "\x00", "")
}

func describeRoots(out *strings.Builder, label string, prior, current []rootInput) {
	before, after := make(map[string]string, len(prior)), make(map[string]string, len(current))
	var oldOrder, newOrder []string
	for _, root := range prior {
		before[root.Path] = root.Digest
	}
	for _, root := range current {
		after[root.Path] = root.Digest
		if old, found := before[root.Path]; found {
			newOrder = append(newOrder, root.Path)
			if old != root.Digest {
				fmt.Fprintf(out, "    Changed %s %q (digest %s → %s)\n", label, root.Path, old, root.Digest)
			}
		} else {
			fmt.Fprintf(out, "    Added %s %q (digest %s)\n", label, root.Path, root.Digest)
		}
	}
	for _, root := range prior {
		if _, found := after[root.Path]; found {
			oldOrder = append(oldOrder, root.Path)
		} else {
			fmt.Fprintf(out, "    Removed %s %q (digest %s)\n", label, root.Path, root.Digest)
		}
	}
	if !slices.Equal(oldOrder, newOrder) {
		fmt.Fprintf(out, "    Reordered %ss: %q → %q\n", label, oldOrder, newOrder)
	}
}

func describeInputs(out *strings.Builder, prior, current []fileInput, label string) {
	if slices.Equal(prior, current) {
		return
	}
	sameOrder := len(prior) == len(current)
	for i := 0; sameOrder && i < len(current); i++ {
		sameOrder = prior[i].Path == current[i].Path && prior[i].Kind == current[i].Kind
	}
	if !sameOrder {
		fmt.Fprintln(out, "  "+label)
	}
	for _, input := range current {
		pos := slices.IndexFunc(prior, func(candidate fileInput) bool {
			return candidate.Path == input.Path && candidate.Kind == input.Kind
		})
		kind := input.Kind
		if kind == "staticlib" {
			kind = "static"
		}
		if pos < 0 {
			fmt.Fprintf(out, "  Added %s input %s (%s)\n", kind, input.Path, input.Digest)
		} else if from := prior[pos].Digest; from != input.Digest {
			fmt.Fprintf(out, "  %s input digest changed for %s: %s → %s\n", kind, input.Path, from, input.Digest)
		}
	}
	for _, input := range prior {
		if !slices.ContainsFunc(current, func(candidate fileInput) bool {
			return candidate.Path == input.Path && candidate.Kind == input.Kind
		}) {
			fmt.Fprintf(out, "  Removed %s input %s (%s)\n", input.Kind, input.Path, input.Digest)
		}
	}
}
