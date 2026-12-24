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

	"kaede/internal/actioncache"
	"kaede/internal/platform"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
)

// nativeToolSandbox 管理本次原生构建共用的 Windows 工具沙箱和只读工具目录，
// 各条命令另有独立的输入与输出区域。
type nativeToolSandbox struct {
	once    sync.Once
	session *platform.WindowsToolSandbox
	toolDir string
	linked  bool
	err     error
}

// open 首次使用时建立会话。优先连接已持有租约的发行目录，无法连接时复制所需工具文件。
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
			// 用户的 MinGW 安装根目录还可能存放其他软件、构建树和个人文件，仅复制原生工具相关目录。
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

// close 先移除本次创建的工具目录链接，再释放沙箱会话。保留两步中遇到的错误。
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

// sandboxFile 记录私有输出到宿主目标的对应关系，依赖文件在写回前需要恢复原始路径。
type sandboxFile struct {
	from, to string
	depfile  bool
}

// sandboxRead 保存复制时的文件身份和元数据，供命令完成后检查输入是否已被替换或修改。
type sandboxRead struct {
	path string
	info fs.FileInfo
}

// sandboxInvocation 保存单条命令的路径映射、读写记录和驱动模式。与其他命令共享会话，
// 但不共享可写工作目录。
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

// sandboxCommand 将命令放入 Windows 工具沙箱，并在核实输入后写回产物。
// 一旦进入沙箱路径，即使准备失败也返回已处理，防止上层在沙箱外重试。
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
	// 工作目录可供工具写入，输入树单独置于只读目录。两者都在本条命令结束后清理。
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
		// 模块扫描器会把 -- 之后的部分转给编译驱动，文件系统映射参数应放在驱动名之后。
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
	// CreateProcessW 对当前目录长度另有限制，即使编译器能够用绝对路径打开相同目录中的文件。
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

// sandboxWithin 用相对路径的本地性判断词法包含关系，排除跨卷路径和越过根目录的路径。
func sandboxWithin(root, name string) bool {
	if root == "" || name == "" {
		return false
	}
	rel, err := filepath.Rel(root, name)
	return err == nil && filepath.IsLocal(rel)
}

// drivePath 将会话物理目录换成工具进程可见的短盘符路径。
func (s *sandboxInvocation) drivePath(physical string) string {
	rel, _ := filepath.Rel(s.session.Root, physical)
	return filepath.Join(s.session.Drive, rel)
}

// shadow 工具链使用共享的只读目录，其他输入按宿主卷名摘要分区，
// 避免不同盘符的同名路径相互覆盖。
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

// original 将编译器返回的依赖路径还原到宿主。处理短工作目录、原始名称和沙箱盘符，
// 拒绝未知来源。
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
		// 源码中的绝对包含路径可通过虚拟文件系统保持原名，与盘符别名一样需要核对。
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
	// 核对工具实际读取的副本与原文件，防止依赖清单记录与编译输入不相符的内容。
	if err := compareSandboxRead(original, physical); err != nil {
		return "", err
	}
	return original, nil
}

// readTree 镜像尚未覆盖的目录，跳过仓库元数据、构建状态及缓存等排除路径。
// 成功后才登记可用根目录。
func (s *sandboxInvocation) readTree(path string) error {
	if path == "" || sandboxWithin(s.toolchain, path) || slices.ContainsFunc(s.roots, func(root string) bool { return sandboxWithin(root, path) }) && fileExists(s.shadow(path)) {
		return nil
	}
	err := mirrorWindowsTree(s.ctx, path, s.shadow(path), func(candidate string) bool {
		if strings.EqualFold(filepath.Base(candidate), ".git") || strings.EqualFold(filepath.Base(candidate), ".kaede") {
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

// fileExists 用于判断对应的沙箱副本是否已可访问，决定是否需要再复制一次。
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readPath 从命令工作目录解析相对输入。复用已有副本，按需补齐显式指定的文件或目录。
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
		// 保留缺失目录的映射，由 Clang 按正常的包含查找规则决定是否报错。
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

// outputPath 为每个绝对输出路径分配独立子目录并记录回写目标，允许多份产物具有相同文件名。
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

// arguments 按驱动选项识别读路径、写路径和纯标签，分别改写，
// 保留原始参数供其他操作和缓存使用。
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
			// P1689 仅记录主输出标签，不会创建对应文件。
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
				// 通过虚拟文件系统以原路径访问已校验的副本。重新打开序列化语法树时，
				// Clang 需要相同名称才能识别先前受 pragma once 保护的文件。
				args[i] = filepath.ToSlash(arg)
			}
			if preprocessedAssembly {
				args[i] = filepath.ToSlash(args[i])
			}
		default:
			args[i], err = s.rebaseFlag(arg)
			if strings.HasPrefix(arg, "-ffile-prefix-map=") && args[i] != arg {
				// 同一源码可通过沙箱盘符或文件映射中的原始名称访问，两种拼写都需要路径映射。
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

// assemblyDebugMaps 为预处理汇编行标记中的反斜杠和非 ASCII 字节补充转义后的调试路径映射。
func assemblyDebugMaps(args []string) []string {
	// Clang 的集成汇编器会在 DWARF 中保留行标记里经过转义的路径。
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

// rebaseFlag 处理路径直接嵌在选项值中的情形。模块名、映射目标和路径分隔符形式保持不变。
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

// environment 重建沙箱内的 PATH 与临时目录变量，保留上层已筛选的其他环境项。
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

// overlay 为 Clang 生成目录映射，只保留未被父目录覆盖的根，
// 使工具按原路径读取隔离后的文件。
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

// verify 在写回输出前检查镜像时记录的文件身份、大小与修改时间，发现输入变化即中止。
func (s *sandboxInvocation) verify() error {
	for _, read := range s.reads {
		info, err := os.Stat(read.path)
		if err != nil || !os.SameFile(read.info, info) || info.Size() != read.info.Size() || !info.ModTime().Equal(read.info.ModTime()) {
			return fmt.Errorf("WORKSPACE_CHANGED: native input changed during the command: %s", read.path)
		}
	}
	return nil
}

// restoreOutputs 只从会话根内打开普通输出文件，依赖清单先还原路径再原子写回。
// 失败时仅尝试取回依赖清单，便于配置探测识别缺失输入。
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

// mirrorWindowsTree 规范化显式根目录后遍历并复制，调用方可以裁剪子树，
// 并选择是否记录各项的初始文件信息。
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
			// 无关的悬空链接不作为输入复制，若源码显式引用缺失文件，仍由编译器报告。
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() && !entry.IsDir() {
			// 只解析显式指定为输入根的目录链接，不沿遍历途中发现的目录链接继续进入其他目录。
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

// mirrorWindowsFile 只复制普通文件，打开后核对文件身份和元数据，复制完成后同步修改时间。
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

// compareSandboxRead 比较原文件与工具所见副本的 SHA-256 摘要，
// 避免仅凭路径或时间戳认定两者相同。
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
