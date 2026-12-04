package actioncache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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
	Workspace string
	Package   string
	Name      string
	Kind      string
	Current   diagnosticAction
	Previous  diagnosticAction
}

func (s store) diagnostics(workspace string) string {
	dir := filepath.Join(s.dir, "diagnostics", "actions")
	if workspace == "" {
		return dir
	}
	return filepath.Join(dir, digestName(fingerprint("workspace/v1", pathID(workspace))))
}

func (s store) record(a Action, result Result, value evidence) error {
	id := fingerprint("diagnostic-identity/v1", []string{pathID(a.Workspace), a.Package, a.Kind, a.Name})
	path := filepath.Join(s.diagnostics(a.Workspace), digestName(id)+".json")
	value.Base.Features = a.Features
	current := diagnosticAction{
		Key: result.Key, Discovery: result.declaredKey, Hit: result.Hit, Scanned: result.Scanned,
		Reason: result.Reason, Evidence: value,
	}
	if previous, ok := loadMatchingDiagnostic(path, a); ok && previous.Workspace == a.Workspace && reflect.DeepEqual(previous.Current, current) {
		return nil
	}
	release, err := s.lock(context.Background(), id)
	if err != nil {
		return err
	}
	defer release()
	record := diagnosticRecord{Workspace: a.Workspace, Package: a.Package, Name: a.Name, Kind: a.Kind, Current: current}
	if previous, ok := loadMatchingDiagnostic(path, a); ok {
		if previous.Workspace == a.Workspace && reflect.DeepEqual(previous.Current, current) {
			return nil
		}
		record.Previous = previous.Previous
		if validDigest(previous.Current.Key) && previous.Current.Key != result.Key {
			record.Previous = previous.Current
		}
	}
	return writeJSON(path, record)
}

func loadMatchingDiagnostic(path string, a Action) (diagnosticRecord, bool) {
	var record diagnosticRecord
	ok := readJSON(path, &record) && pathID(record.Workspace) == pathID(a.Workspace) && record.Package == a.Package &&
		record.Name == a.Name && record.Kind == a.Kind
	return record, ok
}

// Explain compares the last two distinct verified inputs for each action of a
// package or target in the named workspace. Diagnostics do not authorize cache restores.
func Explain(cacheDir, workspace, name string) (string, error) {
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
	for _, entry := range entries {
		var record diagnosticRecord
		if !entry.Type().IsRegular() || !isMappingName(entry.Name()) ||
			!readJSON(filepath.Join(dir, entry.Name()), &record) || pathID(record.Workspace) != pathID(abs) {
			continue
		}
		records = append(records, record)
	}
	records = matchingRecords(records, name)
	if len(records) == 0 {
		return fmt.Sprintf("No cached action candidates for %s in workspace %s (cache %s).\n", name, abs, cacheDir), nil
	}
	slices.SortFunc(records, func(a, b diagnosticRecord) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	var out strings.Builder
	for _, record := range records {
		fmt.Fprintf(&out, "%s %s\n", record.Kind, record.Name)
		current, prior := record.Current, record.Previous
		if features := current.Evidence.Base.Features; len(features) > 0 {
			fmt.Fprintf(&out, "  Enabled build features: %s\n", strings.Join(features, ", "))
		}
		if current.Key == "" {
			fmt.Fprintf(&out, "  Cache disabled (%s)\n", current.Reason)
			continue
		}
		operation := "executed"
		if current.Hit {
			operation = "restored"
		}
		if current.Scanned {
			operation += " after dependency scan"
		}
		fmt.Fprintf(&out, "  %s %s\n", operation, current.Key)
		if !validDigest(prior.Key) {
			fmt.Fprintln(&out, "  No distinct prior candidate")
			continue
		}
		describeChanges(&out, prior.Evidence, current.Evidence)
	}
	return out.String(), nil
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
		if (record.Kind != "link" && record.Kind != "archive") || (pkg != "" && pkg != record.Package) {
			continue
		}
		if i := strings.LastIndexByte(record.Name, '/'); i >= 0 && record.Name[i+1:] == target {
			units[record.Package] = append(units[record.Package], record.Name[:i+1])
		}
	}
	for _, record := range records {
		if slices.ContainsFunc(units[record.Package], func(unit string) bool {
			return strings.HasPrefix(record.Name, unit)
		}) {
			selected = append(selected, record)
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
	}
	if !slices.Equal(a.Features, b.Features) {
		fmt.Fprintf(out, "  Enabled build features changed: %q → %q\n", a.Features, b.Features)
	}
	if !slices.Equal(a.Environment, b.Environment) {
		fmt.Fprintln(out, "  Effective environment changed")
	}
	if !slices.Equal(a.ImmutableRoots, b.ImmutableRoots) {
		fmt.Fprintln(out, "  Immutable toolchain or sysroot trees changed")
	}
	if !slices.Equal(a.SearchRoots, b.SearchRoots) {
		fmt.Fprintln(out, "  Ordered include search roots or directory entries changed")
	}
	if !slices.Equal(a.OutputNames, b.OutputNames) {
		fmt.Fprintln(out, "  Declared output names changed")
	}
	describeInputs(out, a.Inputs, b.Inputs, "Ordered declared inputs changed")
	describeInputs(out, prior.Reads, current.Reads, "Resolved compiler dependencies changed")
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
