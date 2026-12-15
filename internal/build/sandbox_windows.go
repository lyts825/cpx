package build

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"

	"cpx/internal/actioncache"
	"cpx/internal/platform"
	"cpx/internal/timings"
	"cpx/internal/toolchain"
)

type nativeToolSandbox struct {
	once    sync.Once
	session *platform.WindowsToolSandbox
	toolDir string
	linked  bool
	err     error
}

func (s *nativeToolSandbox) open(ctx context.Context, tools *toolchain.Tools) error {
	s.once.Do(func() {
		s.session, s.err = platform.OpenWindowsToolSandbox(ctx)
		if s.err != nil {
			return
		}
		s.toolDir = filepath.Join(s.session.Root, "tool")
		if tools.LeasedRelease() && s.session.LinkReleaseTree(tools.Root) {
			s.linked = true
			return
		}
		if s.err = s.session.MkdirReadOnly(s.toolDir); s.err != nil {
			return
		}
		var skip func(string) bool
		if tools.HostGNU() {
			// A user MinGW installation may also contain unrelated packages,
			// build trees and personal files. Only stage native tool directories.
			skip = func(path string) bool {
				if filepath.Dir(path) == tools.Root {
					switch strings.ToLower(filepath.Base(path)) {
					case "bin", "include", "lib", "lib64", "libexec", "x86_64-w64-mingw32", "x86_64-w64-windows-gnu":
						return false
					}
					return true
				}
				return false
			}
		}
		if err := mirrorWindowsTree(ctx, tools.Root, s.toolDir, skip, nil); err != nil {
			s.err = fmt.Errorf("stage toolchain %s: %w", tools.Root, err)
		}
	})
	return s.err
}

func (s *nativeToolSandbox) close() error {
	if s.session == nil {
		return nil
	}
	var err error
	if s.linked {
		err = platform.Remove(s.toolDir)
		s.linked = false
	}
	err = errors.Join(err, s.session.Close())
	if err == nil {
		s.session = nil
	}
	return err
}

type sandboxFile struct {
	from, to string
	depfile  bool
}

type sandboxRead struct {
	path string
	info fs.FileInfo
}

type sandboxInvocation struct {
	ctx             context.Context
	session         *platform.WindowsToolSandbox
	root, directory string
	inputs          string
	shortDirectory  string
	toolchain       string
	toolDir         string
	volumes         map[string]string
	excluded        []string
	roots           []string
	reads           []sandboxRead
	outputs         []sandboxFile
	dependencyLabel string
	stablePCHPaths  bool
	moduleScan      bool
}

func (b executor) sandboxCommand(ctx context.Context, dir, tool string, args []string, stdout, stderr io.Writer) (handled bool, resultErr error) {
	if b.scratch == nil || b.opt.Tools.Root == "" {
		return false, nil
	}
	staged := timings.Start(ctx, timings.Sandbox)
	defer func() {
		if staged != nil {
			staged()
		}
	}()
	sandbox := &b.scratch.sandbox
	if err := sandbox.open(ctx, b.opt.Tools); err != nil {
		return true, err
	}
	if !sandboxWithin(b.opt.Tools.Root, tool) {
		return true, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: tool %q is outside its verified root", tool)
	}
	callDir, err := os.MkdirTemp(filepath.Join(sandbox.session.Root, "work"), "call-")
	if err != nil {
		return true, fmt.Errorf("create native command staging: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(callDir)) }()
	inputDir := filepath.Join(sandbox.session.Root, filepath.Base(callDir))
	if err := sandbox.session.MkdirReadOnly(inputDir); err != nil {
		return true, fmt.Errorf("create native input staging: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(inputDir)) }()
	call := sandboxInvocation{ctx: ctx, session: sandbox.session, root: callDir, directory: dir, inputs: inputDir,
		toolchain: b.opt.Tools.Root, toolDir: sandbox.toolDir, volumes: make(map[string]string),
		excluded: []string{b.opt.CacheDir, sandbox.session.Root, b.stage}, moduleScan: moduleScannerExecutable(tool),
		stablePCHPaths: slices.Contains(args, "-include-pch") || slices.Contains(args, "-fmodules-embed-all-files")}
	if err := call.readTree(b.opt.Root); err != nil {
		return true, fmt.Errorf("stage workspace: %w", err)
	}
	if err := call.readTree(dir); err != nil {
		return true, fmt.Errorf("stage package directory: %w", err)
	}
	args, err = call.arguments(args, strings.EqualFold(tool, b.opt.Tools.AR))
	if err != nil {
		return true, fmt.Errorf("stage native command arguments: %w", err)
	}
	mappedTool := call.drivePath(call.shadow(tool))
	if !b.opt.Tools.GCC() && !b.opt.Tools.CL() && !strings.EqualFold(tool, b.opt.Tools.AR) && !strings.EqualFold(tool, b.opt.Tools.Linker) {
		overlay, err := call.overlay()
		if err != nil {
			return true, err
		}
		if call.moduleScan {
			driver := slices.Index(args, "--") + 2
			args = slices.Insert(args, driver, "-vfsoverlay", overlay)
		} else {
			args = append([]string{"-vfsoverlay", overlay}, args...)
		}
	}
	responses := b
	responses.stage = callDir
	args, _, err = responses.responseArguments(mappedTool, args)
	if err != nil {
		return true, err
	}
	for i, value := range args {
		if filename, ok := strings.CutPrefix(value, "@"); ok && sandboxWithin(callDir, filename) {
			args[i] = "@" + call.drivePath(filename)
		}
	}
	cmd := exec.CommandContext(ctx, mappedTool, args...)
	physicalDirectory := call.shadow(dir)
	cmd.Dir = call.drivePath(physicalDirectory)
	// CreateProcessW rejects a long current directory even when the same
	// directory can be addressed by the compiler's absolute input paths.
	if len(utf16.Encode([]rune(cmd.Dir))) >= 248 {
		cmd.Dir, err = sandbox.session.ShortDirectory(physicalDirectory, filepath.Join(callDir, "cwd"))
		if err != nil {
			return true, err
		}
		call.shortDirectory = cmd.Dir
	}
	cmd.Env = call.environment(b.env)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	staged()
	staged = nil
	runErr := sandbox.session.Run(ctx, cmd)
	if err := ctx.Err(); err != nil {
		return true, errors.Join(runErr, err)
	}
	if err := call.verify(); err != nil {
		return true, err
	}
	return true, errors.Join(runErr, call.restoreOutputs(runErr == nil))
}

func sandboxWithin(root, name string) bool {
	if root == "" || name == "" {
		return false
	}
	rel, err := filepath.Rel(root, name)
	return err == nil && filepath.IsLocal(rel)
}

func (s *sandboxInvocation) drivePath(physical string) string {
	rel, _ := filepath.Rel(s.session.Root, physical)
	return filepath.Join(s.session.Drive, rel)
}

func (s *sandboxInvocation) shadow(path string) string {
	path = filepath.Clean(path)
	if sandboxWithin(s.toolchain, path) {
		rel, _ := filepath.Rel(s.toolchain, path)
		return filepath.Join(s.toolDir, rel)
	}
	volume := filepath.VolumeName(path)
	id := digest(strings.ToLower(volume))[:12]
	s.volumes[id] = volume
	return filepath.Join(s.inputs, id, strings.TrimLeft(path[len(volume):], `\/`))
}

func (s *sandboxInvocation) original(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return path, nil
	}
	if sandboxWithin(s.shortDirectory, path) {
		rel, _ := filepath.Rel(s.shortDirectory, path)
		original := filepath.Join(s.directory, rel)
		return original, compareSandboxRead(original, s.shadow(original))
	}
	if !sandboxWithin(s.session.Drive, path) {
		// Absolute includes in the source can use their original spelling
		// through the overlay. Verify those reads as well as drive aliases.
		for _, root := range s.roots {
			if sandboxWithin(root, path) {
				return path, compareSandboxRead(path, s.shadow(path))
			}
		}
		return "", fmt.Errorf("compiler returned dependency outside its sandbox %q", path)
	}
	rel, _ := filepath.Rel(s.session.Drive, path)
	physical := filepath.Join(s.session.Root, rel)
	if sandboxWithin(s.toolDir, physical) {
		rel, _ := filepath.Rel(s.toolDir, physical)
		return filepath.Join(s.toolchain, rel), nil
	}
	rel, err := filepath.Rel(s.inputs, physical)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("compiler returned unknown dependency %q", path)
	}
	id, leaf, _ := strings.Cut(rel, string(filepath.Separator))
	volume, ok := s.volumes[id]
	if !ok || leaf == "" {
		return "", fmt.Errorf("compiler returned unknown dependency %q", path)
	}
	original := filepath.Join(volume+string(filepath.Separator), leaf)
	if err := compareSandboxRead(original, physical); err != nil {
		return "", err
	}
	return original, nil
}

func (s *sandboxInvocation) readTree(path string) error {
	if path == "" || sandboxWithin(s.toolchain, path) || slices.ContainsFunc(s.roots, func(root string) bool { return sandboxWithin(root, path) }) && fileExists(s.shadow(path)) {
		return nil
	}
	err := mirrorWindowsTree(s.ctx, path, s.shadow(path), func(candidate string) bool {
		if strings.EqualFold(filepath.Base(candidate), ".git") || strings.EqualFold(filepath.Base(candidate), ".cpx") {
			return true
		}
		return slices.ContainsFunc(s.excluded, func(excluded string) bool {
			return strings.EqualFold(filepath.Clean(excluded), filepath.Clean(candidate))
		})
	}, &s.reads)
	if err == nil {
		s.roots = append(s.roots, path)
	}
	return err
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (s *sandboxInvocation) readPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.directory, path)
	}
	physical := s.shadow(path)
	if sandboxWithin(s.toolchain, path) || fileExists(physical) {
		return s.drivePath(physical), nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		// Clang handles an absent declared include directory on its own.
		return s.drivePath(physical), nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		err = s.readTree(path)
	} else {
		err = mirrorWindowsFile(path, physical, info)
		s.reads = append(s.reads, sandboxRead{path: path, info: info})
	}
	return s.drivePath(physical), err
}

func (s *sandboxInvocation) outputPath(path string, depfile bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("native output %q is not absolute", path)
	}
	path = filepath.Clean(path)
	physical := filepath.Join(s.root, "outputs", fmt.Sprintf("%d", len(s.outputs)), filepath.Base(path))
	if err := os.MkdirAll(filepath.Dir(physical), 0o755); err != nil {
		return "", err
	}
	s.outputs = append(s.outputs, sandboxFile{from: physical, to: path, depfile: depfile})
	return s.drivePath(physical), nil
}

func (s *sandboxInvocation) arguments(args []string, archiver bool) ([]string, error) {
	args = slices.Clone(args)
	preprocessedAssembly := !archiver && slices.Contains(args, "assembler-with-cpp")
	for i := range args {
		arg := args[i]
		var err error
		switch {
		case i > 0 && args[i-1] == "-MT":
			s.dependencyLabel = arg
		case s.moduleScan && i > 0 && args[i-1] == "-o":
			// P1689 carries a primary-output label without creating it.
		case i > 0 && (args[i-1] == "-o" || args[i-1] == "-MF" || args[i-1] == "--out-implib" || archiver && args[i-1] == "rcsD") || i > 1 && args[i-2] == "--out-implib" && args[i-1] == "-Xlinker":
			if arg != "-Xlinker" {
				args[i], err = s.outputPath(arg, args[i-1] == "-MF")
			}
		case strings.HasPrefix(arg, "/Fo") && filepath.IsAbs(strings.TrimPrefix(arg, "/Fo")):
			var mapped string
			mapped, err = s.outputPath(strings.TrimPrefix(arg, "/Fo"), false)
			args[i] = "/Fo" + mapped
		case strings.HasPrefix(arg, "/out:") || strings.HasPrefix(arg, "/implib:"):
			flag, name, _ := strings.Cut(arg, ":")
			var mapped string
			mapped, err = s.outputPath(name, false)
			args[i] = flag + ":" + mapped
		case filepath.IsAbs(arg) || i > 0 && (args[i-1] == "-I" || args[i-1] == "-iquote" || args[i-1] == "-isystem" || args[i-1] == "-include" || args[i-1] == "-isysroot" || args[i-1] == "-T"):
			args[i], err = s.readPath(arg)
			if s.stablePCHPaths && filepath.IsAbs(arg) && !sandboxWithin(s.toolchain, arg) && i > 0 &&
				slices.Contains([]string{"-I", "-iquote", "-isystem", "-include", "-isysroot"}, args[i-1]) {
				// The VFS exposes the verified shadow under its original
				// spelling. Clang needs that spelling to identify prior
				// pragma-once reads when it reopens the serialized AST.
				args[i] = filepath.ToSlash(arg)
			}
			if preprocessedAssembly {
				args[i] = filepath.ToSlash(args[i])
			}
		default:
			args[i], err = s.rebaseFlag(arg)
			if strings.HasPrefix(arg, "-ffile-prefix-map=") && args[i] != arg {
				// The compiler can see either spelling for a source also
				// accessible under its original name through the overlay.
				args = append(args, arg)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if preprocessedAssembly {
		args = assemblyDebugMaps(args)
	}
	return args, nil
}

func assemblyDebugMaps(args []string) []string {
	// Clang's preprocessor escapes backslashes and UTF-8 bytes in line
	// markers. Its integrated assembler keeps the escaped spelling in DWARF.
	for _, flag := range args {
		mapping, ok := strings.CutPrefix(flag, "-ffile-prefix-map=")
		if !ok {
			continue
		}
		from, to, ok := strings.Cut(mapping, "=")
		if !ok {
			continue
		}
		var escaped strings.Builder
		for i := range len(from) {
			c := from[i]
			switch {
			case c == '\\':
				escaped.WriteString(`\\`)
			case c > '~':
				fmt.Fprintf(&escaped, `\%03o`, c)
			default:
				escaped.WriteByte(c)
			}
		}
		if escaped.String() != from {
			args = append(args, "-fdebug-prefix-map="+escaped.String()+"="+to)
		}
	}
	return args
}

func (s *sandboxInvocation) rebaseFlag(arg string) (string, error) {
	if mapping, ok := strings.CutPrefix(arg, "-fmodule-file="); ok {
		name, file, found := strings.Cut(mapping, "=")
		if found && filepath.IsAbs(file) {
			mapped, err := s.readPath(file)
			return "-fmodule-file=" + name + "=" + mapped, err
		}
	}
	for _, flag := range []string{"--ld-path=", "--sysroot=", "-resource-dir=", "-B", "-L", "/libpath:", "/wholearchive:"} {
		if path, ok := strings.CutPrefix(arg, flag); ok && filepath.IsAbs(path) {
			mapped, err := s.readPath(path)
			return flag + mapped, err
		}
	}
	if mapping, ok := strings.CutPrefix(arg, "-ffile-prefix-map="); ok {
		from, to, found := strings.Cut(mapping, "=")
		if found && filepath.IsAbs(from) {
			mapped := s.drivePath(s.shadow(from))
			separator := string(filepath.Separator)
			if strings.HasSuffix(from, "/") {
				mapped = filepath.ToSlash(mapped)
				separator = "/"
			}
			return "-ffile-prefix-map=" + strings.TrimRight(mapped, `\/`) + separator + "=" + to, nil
		}
	}
	return arg, nil
}

func (s *sandboxInvocation) environment(env []string) []string {
	result := make([]string, 0, len(env)+4)
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "PATH", "TEMP", "TMP", "TMPDIR":
		default:
			result = append(result, item)
		}
	}
	temp := s.drivePath(s.root)
	return append(result, "PATH="+s.drivePath(filepath.Join(s.toolDir, "bin")), "TEMP="+temp, "TMP="+temp, "TMPDIR="+temp)
}

func (s *sandboxInvocation) overlay() (string, error) {
	type directoryMapping struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		External string `json:"external-contents"`
	}
	var roots []directoryMapping
	for i, root := range s.roots {
		covered := false
		for j, parent := range s.roots {
			if i != j && sandboxWithin(parent, root) && (!strings.EqualFold(parent, root) || j < i) {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, directoryMapping{"directory-remap", filepath.ToSlash(root), filepath.ToSlash(s.drivePath(s.shadow(root)))})
		}
	}
	overlay := struct {
		Version          int                `json:"version"`
		UseExternalNames bool               `json:"use-external-names"`
		Roots            []directoryMapping `json:"roots"`
	}{Roots: roots}
	data, err := json.Marshal(overlay)
	if err != nil {
		return "", err
	}
	path := filepath.Join(s.root, "files.json")
	return s.drivePath(path), os.WriteFile(path, data, 0o600)
}

func (s *sandboxInvocation) verify() error {
	for _, read := range s.reads {
		info, err := os.Stat(read.path)
		if err != nil || !os.SameFile(read.info, info) || info.Size() != read.info.Size() || !info.ModTime().Equal(read.info.ModTime()) {
			return fmt.Errorf("WORKSPACE_CHANGED: native input changed during the command: %s", read.path)
		}
	}
	return nil
}

func (s *sandboxInvocation) restoreOutputs(succeeded bool) error {
	root, err := os.OpenRoot(s.session.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, output := range s.outputs {
		if !succeeded && !output.depfile {
			continue
		}
		rel, _ := filepath.Rel(s.session.Root, output.from)
		file, err := root.Open(rel)
		if errors.Is(err, fs.ErrNotExist) && !succeeded {
			continue
		}
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return fmt.Errorf("native output %s is not a regular file", output.to)
		}
		err = platform.AtomicWrite(output.to, 0o644, func(w io.Writer) error {
			if !output.depfile {
				_, err := io.Copy(w, file)
				return err
			}
			data, err := io.ReadAll(file)
			if err != nil {
				return err
			}
			dataString, err := actioncache.RebaseDepfile(string(data), s.dependencyLabel, s.original)
			if err != nil {
				return err
			}
			_, err = io.WriteString(w, dataString)
			return err
		})
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func mirrorWindowsTree(ctx context.Context, source, destination string, skip func(string) bool, reads *[]sandboxRead) error {
	resolved, err := platform.CanonicalPath(source)
	if err != nil {
		return fmt.Errorf("resolve filesystem input %s: %w", source, err)
	}
	return filepath.WalkDir(resolved, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(resolved, path)
		original := filepath.Join(source, rel)
		if rel != "." && skip != nil && skip(original) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) && !entry.IsDir() && entry.Type()&fs.ModeType != 0 {
			// An unrelated dangling link is not a compiler input. Explicit
			// include lookup still reports a missing input via clang.
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() && !entry.IsDir() {
			// Copy a reparse directory when it is an explicit input root,
			// never follow arbitrary directory links found during a walk.
			return nil
		}
		out := filepath.Join(destination, rel)
		if reads != nil {
			*reads = append(*reads, sandboxRead{path: original, info: info})
		}
		if info.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		return mirrorWindowsFile(path, out, info)
	})
}

func mirrorWindowsFile(source, destination string, before fs.FileInfo) error {
	if !before.Mode().IsRegular() {
		return fmt.Errorf("native input %s is not a regular file", source)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(before, opened) || before.Size() != opened.Size() || !before.ModTime().Equal(opened.ModTime()) {
		return fmt.Errorf("WORKSPACE_CHANGED: native input changed while opening %s", source)
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	return os.Chtimes(destination, before.ModTime(), before.ModTime())
}

func compareSandboxRead(original, shadow string) error {
	read := func(path string) ([sha256.Size]byte, error) {
		var result [sha256.Size]byte
		input, err := os.Open(path)
		if err != nil {
			return result, err
		}
		defer input.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, input); err != nil {
			return result, err
		}
		copy(result[:], hash.Sum(nil))
		return result, nil
	}
	a, err := read(original)
	if err != nil {
		return err
	}
	b, err := read(shadow)
	if err != nil {
		return err
	}
	if a != b {
		return fmt.Errorf("WORKSPACE_CHANGED: native dependency changed during the command: %s", original)
	}
	return nil
}
