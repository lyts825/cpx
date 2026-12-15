package actioncache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/platform"
	"cpx/internal/teamcache"
	"cpx/internal/timings"
)

// Input describes a file that a native command reads. LogicalPath identifies a
// staged file without including the physical staging directory in the key.
// An Artifact from the active session can supply the bytes for Path lazily.
type Input struct {
	Path        string
	Kind        string
	LogicalPath string
	Artifact    *Artifact
	// ExpectedSHA256 binds a caller's input audit to the bytes being keyed.
	// It uses lowercase hexadecimal without the action cache's digest prefix.
	ExpectedSHA256 string
}

// ImmutableRoot names a read-only toolchain or store tree whose contents and
// internal link targets have been verified by the caller.
type ImmutableRoot struct {
	Path, Digest string
	LogicalPath  string
}

// Setting describes non-command inputs to an action such as generated header
// visibility or the rendering policy for a probe.
type Setting struct {
	Name, Value string
}

// PrebuiltDependencySetting prefixes the SDK identity settings on consumers.
const PrebuiltDependencySetting = "dependencies.prebuilt."

// Action describes the effective native command. Args should use stable logical
// paths for staged inputs and outputs. Execute writes the supplied output paths,
// and compile actions write a complete (-MD) dependency file.
type Action struct {
	CacheDir       string
	Workspace      string
	Directory      string
	Package        string
	Name           string
	Kind           string
	Target         string // Identifies the diagnostic history for this target triple.
	Profile        string // Identifies the diagnostic history for this build profile.
	TargetName     string // Identifies the build target within its package.
	ToolID         string
	Features       []string
	Settings       []Setting
	Args           []string
	Environment    []string
	Inputs         []Input
	SearchRoots    []string
	ImmutableRoots []ImmutableRoot
	Outputs        []string
	Snapshot       *SearchSnapshot
	UncachedReason string
	// StagingRoot gives generated inputs stable names across native stages.
	StagingRoot string
	// RequireTracked rejects actions whose inputs cannot be verified.
	RequireTracked bool
	// MissingDepfileTarget identifies a dedicated Clang -M -MG scan. Its
	// relative entries describe lookup failures covered by SearchRoots.
	MissingDepfileTarget string
	// OmitUncachedDepfile preserves a tool's ordinary invocation when
	// dependency discovery cannot certify the action.
	OmitUncachedDepfile bool
	// DeferOutputs leaves cacheable outputs in the CAS and returns Artifacts.
	// It requires Session.Run. Uncached outputs are installed immediately.
	DeferOutputs bool
	// PrepareStage optionally initializes a caller-owned staging directory
	// before the action first needs physical inputs or outputs.
	PrepareStage func() error
	// UndefinedByDriver confirms absence in the compiler's built-in and
	// command-line macros for these exact language, target and profile flags.
	// A nil callback or inconclusive result cannot justify a skipped include.
	UndefinedByDriver func(string) bool
	Scan              func(context.Context, string) error
	Execute           func(context.Context, []string, string) error
	paths             []pathMapping
	inputState        *inputValidation
	session           *Session
	shared            *teamcache.Client
	materialized      bool
}

type Result struct {
	Key     string
	Hit     bool
	Scanned bool
	Reason  string
	// Artifacts follows the order of Action.Outputs for a verified Session result.
	Artifacts []*Artifact
	// Verify can recheck the certified inputs after dependent actions run.
	// It is available for successful tracked actions in a session.
	Verify      func() error
	declaredKey string
}

type fileInput struct {
	Path   string
	Kind   string
	Digest string
}

type rootInput struct {
	Path   string
	Digest string
}

type baseKey struct {
	Workspace      string
	Directory      string
	Kind           string
	ToolID         string
	Args           []string
	Environment    []string
	Inputs         []fileInput
	SearchRoots    []rootInput
	ImmutableRoots []rootInput
	OutputNames    []string
	Features       []string  `json:",omitempty"`
	Settings       []Setting `json:",omitempty"`
}

type evidence struct {
	Base  baseKey
	Reads []fileInput
}

var errChanged = errors.New("action inputs changed during execution")

// ErrTimeMacro identifies a dependency scan that cannot certify reproducible
// date and time expansion.
var ErrTimeMacro = errors.New("time-dependent preprocessor macro")

// UnverifiedInput reports why a scanner must leave an action uncached.
func UnverifiedInput(reason string) error { return fmt.Errorf("%w: %s", errUntracked, reason) }

// Run looks up or executes a native action, verifies its inputs, and
// materializes independent output copies.
func Run(ctx context.Context, a Action) (Result, error) {
	if a.DeferOutputs {
		return Result{}, errors.New("deferred action outputs require an action cache session")
	}
	return runAction(ctx, a)
}

func runAction(ctx context.Context, a Action) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// Only the native build session opts in. Never share generator, probe,
	// module, PCH or compiler self-test results.
	if a.session != nil && a.DeferOutputs && (a.Kind == "compile" || a.Kind == "archive" || a.Kind == "link") {
		a.shared = teamcache.FromContext(ctx)
		if a.shared != nil {
			// Revoking trust or switching builders must also invalidate the
			// local mapping, even if --cache-dir was explicitly reused.
			a.Settings = append(slices.Clone(a.Settings),
				Setting{Name: "team.builder.v1", Value: a.shared.Builder()},
				Setting{Name: "team.target", Value: a.Target},
				Setting{Name: "team.profile", Value: a.Profile})
		}
	}
	if err := prepare(&a); err != nil {
		return Result{}, err
	}
	if a.CacheDir != "" && a.session == nil {
		release, err := (store{a.CacheDir}).lease(ctx, platform.SharedLease)
		if err != nil {
			return Result{}, err
		}
		defer release()
	}
	staged := actionStage{destinations: a.Outputs, prepare: a.PrepareStage}
	defer staged.cleanup()
	if a.UncachedReason != "" {
		return executeUncached(ctx, a, &staged, false, a.UncachedReason)
	}
	if a.CacheDir == "" || a.ToolID == "" {
		return executeUncached(ctx, a, &staged, false, "no verified cache directory or toolchain identity")
	}
	var scanned bool
	var changed error
	fresh := false
	for range 3 {
		result, err := run(ctx, a, &staged, fresh)
		scanned = scanned || result.Scanned
		if !errors.Is(err, errChanged) {
			result.Scanned = scanned
			return result, err
		}
		changed = err
		fresh = true
		if err := staged.clear(); err != nil {
			return Result{Scanned: scanned}, err
		}
	}
	return Result{Scanned: scanned}, fmt.Errorf("%s: %w after 3 attempts", a.Name, changed)
}

func prepare(a *Action) error {
	if a.Execute == nil || len(a.Outputs) == 0 {
		return errors.New("action needs an execution function and at least one output")
	}
	var err error
	a.Workspace, err = filepath.Abs(a.Workspace)
	if err != nil {
		return err
	}
	if a.CacheDir != "" {
		a.CacheDir, err = filepath.Abs(a.CacheDir)
		if err != nil {
			return err
		}
	}
	a.Directory = actionPath(a.Workspace, a.Directory)
	if a.StagingRoot != "" {
		a.StagingRoot = actionPath(a.Workspace, a.StagingRoot)
	}
	a.Inputs = slices.Clone(a.Inputs)
	for i := range a.Inputs {
		input := &a.Inputs[i]
		if input.Artifact != nil && (a.session == nil || input.Artifact.session != a.session || input.Path == "") {
			return fmt.Errorf("action input %q requires a path and an artifact from the active session", input.Path)
		}
		input.Path = actionPath(a.Workspace, input.Path)
	}
	a.ImmutableRoots = slices.Clone(a.ImmutableRoots)
	for i := range a.ImmutableRoots {
		a.ImmutableRoots[i].Path = actionPath(a.Workspace, a.ImmutableRoots[i].Path)
		if a.ImmutableRoots[i].Digest == "" {
			a.UncachedReason = "immutable input tree has no verified digest"
		}
	}
	a.Environment = effectiveEnvironment(a.Environment)
	a.Features = slices.Compact(slices.Sorted(slices.Values(a.Features)))
	a.Settings = slices.Clone(a.Settings)
	slices.SortFunc(a.Settings, func(a, b Setting) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	a.Outputs = slices.Clone(a.Outputs)
	outputs := make(map[string]bool)
	for i := range a.Outputs {
		a.Outputs[i] = actionPath(a.Workspace, a.Outputs[i])
		if outputs[pathID(a.Outputs[i])] {
			return fmt.Errorf("duplicate action output %s", a.Outputs[i])
		}
		outputs[pathID(a.Outputs[i])] = true
	}
	a.SearchRoots = searchRoots(*a)
	a.paths = pathMappings(*a)
	a.inputState = &inputValidation{}
	return nil
}

func effectiveEnvironment(env []string) []string {
	var effective []string
	seen := make(map[string]bool)
	for i := len(env) - 1; i >= 0; i-- {
		entry := env[i]
		key, _, ok := strings.Cut(entry, "=")
		if key == "" || !ok {
			// Windows drive state can have keys such as "=C:".
			key = entry
			if strings.HasPrefix(entry, "=") {
				if n := strings.IndexByte(entry[1:], '='); n >= 0 {
					key = entry[:n+1]
				}
			}
		}
		key = pathID(key)
		if !seen[key] {
			effective = append(effective, entry)
			seen[key] = true
		}
	}
	slices.Sort(effective)
	return effective
}

func run(ctx context.Context, a Action, staged *actionStage, fresh bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	readDone := timings.Start(ctx, timings.CacheRead)
	before, err := readBase(a, fresh)
	readDone()
	if errors.Is(err, errUntracked) {
		return executeUncached(ctx, a, staged, false, err.Error())
	}
	if err != nil {
		return Result{}, err
	}
	preliminary := fingerprint(declaredKeyDomain, before)
	s := store{a.CacheDir}
	release, err := s.lock(ctx, preliminary)
	if err != nil {
		return Result{}, err
	}
	defer release()

	result := Result{Reason: "verified action unavailable", declaredKey: preliminary}
	current := evidence{Base: before}
	publishing := a.shared != nil && a.shared.Publishing()
	if a.Scan != nil {
		readDone = timings.Start(ctx, timings.CacheRead)
		if !publishing {
			current.Reads = s.discovered(preliminary)
		}
		reuse := current.Reads != nil && filesMatch(a, current.Reads)
		readDone()
		if !reuse {
			result.Scanned = true
			if err := a.prepareExecution(ctx, staged); err != nil {
				return result, err
			}
			if err := timings.Command(ctx, timings.Scan, func(ctx context.Context) error { return a.Scan(ctx, staged.scan) }); err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				if a.RequireTracked {
					return result, err
				}
				if errors.Is(err, ErrTimeMacro) || errors.Is(err, errUntracked) {
					return executeUncached(ctx, a, staged, true, err.Error())
				}
				return executeUncached(ctx, a, staged, true, "dependency scan was unavailable")
			}
			current.Reads, err = readDependencies(a, staged.scan)
			if errors.Is(err, errUntracked) {
				return executeUncached(ctx, a, staged, true, err.Error())
			}
			if err != nil {
				return result, err
			}
		}
	}
	result.Key = fingerprint("action/v2", current)
	if s.conflicted(result.Key) {
		return executeUncached(ctx, a, staged, result.Scanned, errConflictingOutputs.Error())
	}
	readDone = timings.Start(ctx, timings.CacheRead)
	// A publishing build may use an existing signed result. On a shared
	// miss it must execute, never sign an arbitrary local cache hit.
	var manifest outputManifest
	var hit bool
	if !publishing {
		manifest, hit = s.matchOutputs(result.Key, a.Outputs)
	}
	if hit && a.DeferOutputs {
		hit = s.verifyOutputs(manifest)
	} else if hit {
		if err := staged.ensure(); err != nil {
			return result, err
		}
		hit = s.restore(manifest, staged.outputs)
	}
	imported := false
	if !hit && a.shared != nil {
		manifest, imported, err = s.fetchShared(ctx, a, result.Key, current.Base)
		if err != nil {
			readDone()
			return result, err
		}
		hit = imported
	}
	readDone()
	if hit {
		if err := verifyInputs(a, preliminary, current.Reads); err != nil {
			return result, err
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !a.DeferOutputs {
			if err := staged.install(a.Outputs); err != nil {
				return result, err
			}
		}
		result.Hit = true
		result.Reason = "verified action restored"
		if imported {
			manifest, err = s.writeMapping(manifest)
			if err != nil {
				return result, err
			}
			result.Reason = "signed Team action restored"
		}
		a.attachArtifacts(&result, manifest)
		a.attachVerifier(&result, preliminary, current.Reads)
		defer timings.Start(ctx, timings.CacheWrite)()
		return result, s.finish(a, preliminary, result, current)
	}
	// Revalidate after waiting for the lock and before invoking the compiler.
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged.outputs, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	var observed []fileInput
	var depErr error
	if a.Scan != nil {
		observed, depErr = readDependencies(a, staged.depfile)
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if a.Scan != nil {
		if !a.RequireTracked && errors.Is(depErr, errUntracked) {
			uncached := Result{Scanned: result.Scanned, Reason: depErr.Error()}
			if err := staged.install(a.Outputs); err != nil {
				return uncached, err
			}
			return uncached, s.record(a, uncached, evidence{})
		}
		if depErr != nil {
			return result, depErr
		}
		if !slices.Equal(current.Reads, observed) {
			return result, fmt.Errorf("%w: scan and compiler dependency lists differ", errChanged)
		}
	}
	defer timings.Start(ctx, timings.CacheWrite)()
	manifest, err = s.publish(result.Key, staged.outputs)
	if !a.RequireTracked && errors.Is(err, errConflictingOutputs) {
		uncached := Result{Scanned: result.Scanned, Reason: err.Error()}
		if err := staged.install(a.Outputs); err != nil {
			return uncached, err
		}
		return uncached, s.record(a, uncached, evidence{})
	} else if err != nil {
		return result, err
	}
	if publishing {
		if err := s.publishShared(ctx, a, manifest, current.Base); err != nil {
			return result, err
		}
	}
	if !a.DeferOutputs {
		if err := staged.install(a.Outputs); err != nil {
			return result, err
		}
	}
	a.attachArtifacts(&result, manifest)
	a.attachVerifier(&result, preliminary, current.Reads)
	return result, s.finish(a, preliminary, result, current)
}

func (a Action) attachVerifier(result *Result, preliminary string, reads []fileInput) {
	if a.session != nil {
		result.Verify = func() error { return verifyInputs(a, preliminary, reads) }
	}
}
func (a Action) execute(ctx context.Context, outputs []string, depfile string) error {
	phase := timings.Compile
	if a.Kind == "link" || a.Kind == "archive" {
		phase = timings.Link
	}
	return timings.Command(ctx, phase, func(ctx context.Context) error { return a.Execute(ctx, outputs, depfile) })
}

func executeUncached(ctx context.Context, a Action, staged *actionStage, scanned bool, reason string) (Result, error) {
	result := Result{Reason: reason, Scanned: scanned}
	if a.RequireTracked {
		return result, fmt.Errorf("%s cannot certify action inputs: %s", a.Name, reason)
	}
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil && !a.OmitUncachedDepfile {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged.outputs, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := staged.install(a.Outputs); err != nil {
		return result, err
	}
	if a.CacheDir != "" {
		return result, (store{a.CacheDir}).record(a, result, evidence{})
	}
	return result, nil
}

func verifyInputs(a Action, want string, reads []fileInput) error {
	base, err := readBase(a, true)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errUntracked) {
		return errChanged
	}
	if err != nil {
		return err
	}
	if fingerprint(declaredKeyDomain, base) != want {
		return fmt.Errorf("%w: declared files or search directory names changed", errChanged)
	}
	if !filesMatch(a, reads) {
		return fmt.Errorf("%w: a discovered dependency changed", errChanged)
	}
	return nil
}

const declaredKeyDomain = "action-declared/v2"
