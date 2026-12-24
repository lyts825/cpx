package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/actioncache"
)

// nativeTask 表示调度图中的一个动作。pending 是还未成功完成的前置动作数，
// dependents 反向记录当前动作完成后需要唤醒的任务。
type nativeTask struct {
	kind, name string
	run        func(context.Context) (bool, error)
	pending    int
	dependents []*nativeTask
}

// after 在建图阶段登记依赖的两端。计数和反向引用必须同步增加，
// 否则任务会提前执行或永远等待。
func (task *nativeTask) after(prerequisite *nativeTask) {
	task.pending++
	prerequisite.dependents = append(prerequisite.dependents, task)
}

// compiledObject 代表能由多个根目标共用的编译结果。生产任务完成后才允许消费 input。
type compiledObject struct {
	key   string
	task  *nativeTask
	input actioncache.Input
}

// nativeArtifact 保存归档或链接动作的共享结果，
// 实际执行位置与每个根目标最终需要的安装位置分开记录。
type nativeArtifact struct {
	key, output, importLibrary string
	task                       *nativeTask
}

// executePlans 先跨计划合并相同配置的编译、预编译头和链接任务，再并发执行。
// 一个动作可服务多个根目标，但每个目的路径必须只对应一种配置。
func (b executor) executePlans(ctx context.Context, plans []*plan, products string) ([]stagedProduct, bool, error) {
	type placement struct {
		unit                  *unit
		output, importLibrary string
	}
	var tasks []*nativeTask
	var configure map[*unit]*nativeTask
	if !b.modulesPrepared {
		tasks, configure = b.configureTasks(plans)
	}
	compiled := make(map[string]*compiledObject)
	pchByConfig := make(map[string]*nativePCH)
	var pchChecks []*nativePCH
	artifacts := make(map[string]*nativeArtifact)
	assigned := make(map[*unit]*nativeArtifact)
	destinations := make(map[string]string)
	var files []pendingProduct
	var placements []placement

	for _, p := range plans {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		// 每个根目标有独立的运行目录。相同运行库可复用，名称相同但来源不同则必须报冲突。
		domain := filepath.Join(products, storageStem(p.root))
		if p.runtimeLibrary != "" {
			p.runtimeFile = filepath.Join(domain, "lib", filepath.Base(p.runtimeLibrary))
			key := "runtime:" + p.runtimeLibrary
			if previous := destinations[p.runtimeFile]; previous != "" && previous != key {
				return nil, false, fmt.Errorf("conflicting runtime configurations for %s", p.runtimeFile)
			} else if previous == "" {
				destinations[p.runtimeFile] = key
				files = append(files, pendingProduct{source: p.runtimeLibrary, destination: p.runtimeFile, mode: 0o755})
			}
		}
		for _, u := range p.units {
			main, importLib := outputNames(b.opt.Target, u)
			if u.prebuilt != nil {
				prebuiltFiles, output, implib, err := placePrebuiltUnit(p, u, domain, main, importLib, b.opt.Target, destinations)
				if err != nil {
					return nil, false, err
				}
				files = append(files, prebuiltFiles...)
				placements = append(placements, placement{u, output, implib})
				continue
			}
			if main == "" {
				continue
			}
			if u.kind == "staticlib" && u != p.root {
				main = filepath.Join("archive", storageStem(u), filepath.Base(main))
			}
			output, implib := filepath.Join(domain, main), ""
			if importLib != "" {
				implib = filepath.Join(domain, importLib)
			}

			objects := make([]*compiledObject, 0, len(u.sources))
			for _, source := range u.sources {
				tool, flags := b.nativeCompileFlags(p, u, source)
				module := p.moduleSource(u, source)
				refs := p.moduleReferences(module)
				var pch *nativePCH
				if !b.opt.Tools.HostGNU() && !b.opt.Tools.CL() && canUsePCH(u, source, module) {
					var created bool
					pch, created = b.pchTask(p, u, source, tool, flags, configure, pchByConfig)
					if created {
						tasks = append(tasks, pch.task)
						pchChecks = append(pchChecks, pch)
					}
				}
				// 这里只做本轮任务去重。模块引用、预编译头和组件选择都可能改变编译结果，
				// 因此不能只用源文件路径合并任务。持久缓存还要核验实际文件内容。
				signatureFlags := flags
				if pch == nil {
					signatureFlags = pchTextualFlags(u, source, flags)
				}
				command := append([]string{u.dir, u.key, source, tool}, signatureFlags...)
				command = append(command, refs.actual...)
				if pch != nil {
					command = append(command, pch.input.LogicalPath)
				}
				if module != nil && module.provides != "" {
					command = append(command, p.moduleProducts[module.provides].input.Path)
				}
				signature := fmt.Sprintf("%q\n%q", command, u.compileFeatures)
				if u.platformLinkage != "" {
					signature += fmt.Sprintf("\nlinkage %q", u.platformLinkage)
				}
				if len(u.componentSelection) != 0 {
					signature += fmt.Sprintf("\n%q", u.componentSelection)
				}
				key := digest(signature)
				object := compiled[key]
				if object == nil {
					object = &compiledObject{key: key}
					directory := filepath.Join(b.stage, "o", strconv.Itoa(len(compiled)))
					name := progressSource(u.dir, source)
					if generated, ok := u.syntheticSources[source]; ok {
						name = "synthesize/" + generated.file
					}
					task := &nativeTask{kind: "compile", name: u.pkg + "/" + name}
					if module != nil && module.provides != "" {
						task.kind = "module-object"
						task.run = func(ctx context.Context) (bool, error) {
							input, hit, err := b.compileModuleObject(ctx, p, u, source, directory, tool, signatureFlags, module)
							object.input = input
							return hit, err
						}
					} else {
						task.run = func(ctx context.Context) (bool, error) {
							input, hit, err := b.compileWithModules(ctx, p, u, source, directory, tool, flags, refs, pch)
							object.input = input
							return hit, err
						}
					}
					object.task = task
					afterConfigure(task, u, configure)
					if pch != nil {
						task.after(pch.task)
					}
					compiled[key] = object
					tasks = append(tasks, task)
				}
				objects = append(objects, object)
			}

			key, prerequisites := b.artifactConfig(p, u, main, importLib, objects, assigned)
			artifact := artifacts[key]
			if artifact == nil {
				task := &nativeTask{kind: "link", name: u.pkg + "/" + u.name}
				if u.kind == "staticlib" {
					task.kind = "archive"
				}
				// 在任务执行时读取各对象的输出。创建闭包时生产动作尚未开始，此时不能提前取值。
				task.run = func(ctx context.Context) (bool, error) {
					inputs := make([]actioncache.Input, len(objects))
					for i, object := range objects {
						inputs[i] = object.input
					}
					if u.kind == "staticlib" {
						return b.archive(ctx, p, u, inputs)
					}
					return b.link(ctx, p, u, inputs)
				}
				for _, object := range objects {
					task.after(object.task)
				}
				for _, prerequisite := range prerequisites {
					task.after(prerequisite)
				}
				artifact = &nativeArtifact{key: key, output: output, importLibrary: implib, task: task}
				artifacts[key] = artifact
				tasks = append(tasks, task)
			}
			assigned[u] = artifact
			// 链接阶段引用共享动作的真实输出。等全部任务结束后，再把各单元改回本计划的安装路径。
			u.output, u.importLibrary = artifact.output, artifact.importLibrary
			for _, file := range []pendingProduct{{source: u.output, destination: output}, {source: u.importLibrary, destination: implib}} {
				if file.destination == "" {
					continue
				}
				if previous := destinations[file.destination]; previous != "" {
					if previous != key {
						return nil, false, fmt.Errorf("conflicting build configurations for %s", file.destination)
					}
					continue
				}
				destinations[file.destination] = key
				files = append(files, file)
			}
			placements = append(placements, placement{u, output, implib})
		}
	}
	allHits := true
	if err := runNativeTasks(ctx, tasks, b.opt.Jobs, func(event Event) {
		allHits = allHits && event.Hit
		if b.opt.Progress != nil {
			b.opt.Progress(event)
		}
	}); err != nil {
		return nil, false, err
	}
	// 先复核预编译头的输入，再整理产物，避免把编译期间已失效的头文件结果交给发布阶段。
	for _, pch := range pchChecks {
		if err := pch.verify(); err != nil {
			return nil, false, fmt.Errorf("PCH_CHANGED: %s: %w", pch.task.name, err)
		}
	}
	for _, placement := range placements {
		placement.unit.output, placement.unit.importLibrary = placement.output, placement.importLibrary
	}
	outputs, err := b.collectProducts(ctx, products, files)
	return outputs, allHits, err
}

// artifactConfig 同时计算本轮产物的去重键和必须先完成的任务。
// 静态归档只收录本单元对象，最终链接还需考虑有序依赖、系统库、运行库及 SDK 身份。
func (b executor) artifactConfig(p *plan, u *unit, output, implib string, objects []*compiledObject, assigned map[*unit]*nativeArtifact) (string, []*nativeTask) {
	var key strings.Builder
	fmt.Fprintf(&key, "%q\n", []string{u.key, u.kind, u.dir, filepath.Base(output)})
	if u.platformLinkage != "" {
		fmt.Fprintf(&key, "linkage %q\n", u.platformLinkage)
	}
	for _, object := range objects {
		fmt.Fprintln(&key, object.key)
	}
	if u.cABI != nil {
		fmt.Fprintf(&key, "c-abi %s\n%q\n%q\n", u.cABI.key, b.cABICompilerArgs(u, false), b.cABICompilerArgs(u, true))
	}
	if len(u.componentSelection) != 0 {
		fmt.Fprintf(&key, "components %q\n", u.componentSelection)
	}
	if u.kind == "staticlib" {
		return digest(key.String()), nil
	}

	tool, flags := linkFlags(b.opt, p, u, output, implib)
	fmt.Fprintf(&key, "%q\n%q\n%q\n", []string{tool, p.runtimeLibrary}, flags, u.linkFeatures)
	libraries := slices.Clone(u.systemLibraries)
	var prerequisites []*nativeTask
	for _, dependency := range u.linkDependencies() {
		provider := dependency.unit
		if provider.kind != "sharedlib" {
			libraries = append(libraries, provider.systemLibraries...)
		}
		if artifact := assigned[provider]; artifact != nil {
			prerequisites = append(prerequisites, artifact.task)
			fmt.Fprintln(&key, artifact.key, dependency.wholeArchive)
		} else if provider.prebuilt != nil {
			fmt.Fprintln(&key, provider.key, provider.prebuilt.sdk.SHA256, dependency.wholeArchive)
		}
	}
	for _, library := range libraries {
		fmt.Fprintf(&key, "%q\n", strings.TrimPrefix(library, "sys:"))
	}
	return digest(key.String()), prerequisites
}

// progressSource 进度信息优先显示包内相对路径，无法相对化时仍保留原路径并统一分隔符。
func progressSource(dir, file string) string {
	if relative, err := filepath.Rel(dir, file); err == nil {
		file = relative
	}
	return filepath.ToSlash(file)
}

// copyBuildProduct 将普通文件复制到新的独占目的路径，未显式给定权限时沿用源文件权限，
// 并报告关闭错误。
func copyBuildProduct(source, destination string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("build product %q is not a regular file", source)
	}
	if mode == 0 {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// runNativeTasks 仅派发前置任务全部成功的动作。调度协程独占就绪队列、计数器和进度回调，
// 工作协程只运行任务并回送结果，因而无需并发修改依赖图。
func runNativeTasks(ctx context.Context, tasks []*nativeTask, jobs int, progress func(Event)) error {
	if jobs == 0 {
		jobs = runtime.NumCPU()
	}
	jobs = min(jobs, len(tasks))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type completion struct {
		task *nativeTask
		hit  bool
		err  error
	}
	results := make(chan completion, jobs)
	ready := make([]*nativeTask, 0, len(tasks))
	for _, task := range tasks {
		if task.pending == 0 {
			ready = append(ready, task)
		}
	}
	// 就绪列表从尾部取出，先反转可让首批独立任务按建图顺序启动。
	slices.Reverse(ready)
	running, completed := 0, 0
	var firstErr error
	for {
		for firstErr == nil && ctx.Err() == nil && running < jobs && len(ready) > 0 {
			last := len(ready) - 1
			task := ready[last]
			ready = ready[:last]
			running++
			go func() {
				hit, err := task.run(ctx)
				results <- completion{task: task, hit: hit, err: err}
			}()
		}
		if running == 0 {
			break
		}
		result := <-results
		running--
		// 首次失败后停止派发并取消同批任务，仍要收完已启动任务的结果，
		// 防止调用方清理暂存目录时仍有工具在写入。
		if result.err != nil {
			if firstErr == nil {
				firstErr = result.err
				cancel()
			}
			continue
		}
		completed++
		if progress != nil {
			progress(Event{Completed: completed, Total: len(tasks), Kind: result.task.kind, Name: result.task.name, Hit: result.hit})
		}
		for _, dependent := range result.task.dependents {
			dependent.pending--
			if dependent.pending == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 没有失败或取消，却仍有未完成的任务，说明剩余节点在互相等待。
	if completed != len(tasks) {
		return fmt.Errorf("build task dependency cycle")
	}
	return nil
}
