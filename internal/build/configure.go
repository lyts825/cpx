package build

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// configureTasks 为具有相同配置键的单元共享生成目录和任务，
// 同时建立从每个单元到前置任务的索引。
func (b executor) configureTasks(plans []*plan) ([]*nativeTask, map[*unit]*nativeTask) {
	byUnit := make(map[*unit]*nativeTask)
	byKey := make(map[string]*nativeTask)
	var tasks []*nativeTask
	for _, p := range plans {
		for _, u := range p.units {
			if len(u.configure) == 0 {
				continue
			}
			key := b.configureKey(p, u)
			u.generatedDir = filepath.Join(b.stage, "g", key[:20])
			task := byKey[key]
			if task == nil {
				task = &nativeTask{kind: "configure", name: u.pkg + "/" + u.name}
				afterConfigure(task, u, byUnit)
				task.run = func(ctx context.Context) (bool, error) { return b.configure(ctx, p, u) }
				byKey[key] = task
				tasks = append(tasks, task)
			}
			byUnit[u] = task
		}
	}
	return tasks, byUnit
}

// afterConfigure 等待自身配置头及可见依赖的公开配置头。多个单元共享任务时，
// 只登记一次等待关系。
func afterConfigure(task *nativeTask, u *unit, configured map[*unit]*nativeTask) {
	seen := make(map[*nativeTask]bool)
	add := func(used *unit) {
		if prerequisite := configured[used]; prerequisite != nil && !seen[prerequisite] {
			seen[prerequisite] = true
			task.after(prerequisite)
		}
	}
	add(u)
	u.visitCompileDependencies(func(used *unit) {
		if used.publicGeneratedDir() != "" {
			add(used)
		}
	})
}

// configureKey 将配置声明、运行库、特性和两种语言的工具参数一并纳入本次构建的去重键。
func (b executor) configureKey(p *plan, u *unit) string {
	// 下游动作会引用生成目录。先将工具命令中的物理路径规范化，使等价配置得到稳定的目录名。
	config, _ := json.Marshal(u.configure)
	value := []string{u.key, b.opt.Target, b.opt.Profile, p.runtime, string(config)}
	if u.platformLinkage != "" {
		value = append(value, "linkage="+u.platformLinkage)
	}
	value = append(value, u.compileFeatures...)
	for _, language := range []string{"c", "c++"} {
		tool, flags := b.probeCompiler(p, u, language, false)
		args := append([]string{u.dir, tool}, flags...)
		value = append(value, actioncache.LogicalArguments(actioncache.Action{
			Workspace: b.opt.Root, CacheDir: b.opt.CacheDir, StagingRoot: b.stage,
			ImmutableRoots: b.compileRoots(u), Args: args,
		})...)
	}
	return digest(strings.Join(value, "\x00"))
}

// configure 按声明顺序生成本单元的各个配置头，仅在所有相关探测与模板动作都命中时报告命中。
func (b executor) configure(ctx context.Context, p *plan, u *unit) (bool, error) {
	if err := b.scratch.prepare(); err != nil {
		return false, err
	}
	allHits := true
	for _, config := range u.configure {
		hit, err := b.configureHeader(ctx, p, u, config)
		if err != nil {
			return false, err
		}
		allHits = allHits && hit
	}
	return allHits, nil
}

// configureHeader 按宏名排序并执行探测，直接写出带防重宏的头文件，或用同一组值渲染模板。
// 导出时还要记录实际头文件内容和探测结果。
func (b executor) configureHeader(ctx context.Context, p *plan, u *unit, config model.Configure) (bool, error) {
	probes := slices.Clone(config.Probes)
	slices.SortFunc(probes, func(a, b model.Probe) int { return cmp.Compare(a.Macro, b.Macro) })
	guard := "CPX_CONFIG_" + strings.ToUpper(filepath.Base(u.generatedDir)+"_"+digest(config.Header)[:16]) + "_H"
	var contents strings.Builder
	if config.Template == "" {
		fmt.Fprintf(&contents, "#ifndef %s\n#define %s\n", guard, guard)
	}
	values := make(map[string]string, len(probes))
	allHits := true
	var receiptProbes []exportGeneratedProbe
	for _, probe := range probes {
		value, hit, err := b.runProbe(ctx, p, u, config, probe)
		if err != nil {
			return false, fmt.Errorf("configure %s %s: %s (%s): %w", u.key, config.Header, probe.Macro, probe.Kind, err)
		}
		allHits = allHits && hit
		values[probe.Macro] = value
		if b.export != nil {
			receiptProbes = append(receiptProbes, exportGeneratedProbe{Macro: probe.Macro, Value: value, Style: probeOutputStyle(probe)})
		}
		if config.Template != "" {
			continue
		}
		// 选择 undef 风格时，值为零的宏保持未定义，以免使用 #ifdef 的代码把零当作已启用。
		if value == "0" && probe.Style == "undef" {
			fmt.Fprintf(&contents, "/* #undef %s */\n", probe.Macro)
		} else {
			fmt.Fprintf(&contents, "#define %s %s\n", probe.Macro, value)
		}
	}
	file := u.generatedHeader(config)
	var templateSHA string
	if config.Template == "" {
		contents.WriteString("#endif\n")
		if err := platform.WriteFile(file, []byte(contents.String()), 0o644); err != nil {
			return false, err
		}
	} else {
		hash, hit, err := b.configureFromTemplate(ctx, p, u, config, probes, values)
		if err != nil {
			return false, fmt.Errorf("configure %s %s: %w", u.key, config.Header, err)
		}
		templateSHA, allHits = hash, allHits && hit
		if b.export != nil {
			data, err := os.ReadFile(file)
			if err != nil {
				return false, err
			}
			contents.Write(data)
		}
	}
	if b.export != nil {
		b.export.recordHeader(u, config, receiptProbes, contents.String(), templateSHA)
	}
	return allHits, nil
}

// syncGeneratedHeaders 在同步 IDE 时单独执行配置任务，将配置头保存到暂存目录以外，
// 并记录调试路径映射。
func syncGeneratedHeaders(ctx context.Context, opt Options, work string, plans []*plan, debugMaps map[string]string) (resultErr error) {
	if !slices.ContainsFunc(plans, func(p *plan) bool {
		return slices.ContainsFunc(p.units, func(u *unit) bool { return len(u.configure) != 0 })
	}) {
		return nil
	}
	scratch := newNativeStage(work)
	defer func() { resultErr = errors.Join(resultErr, scratch.close()) }()
	cache, err := actioncache.OpenSession(ctx, opt.CacheDir)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	env, err := cleanEnvironment(opt)
	if err != nil {
		return err
	}
	b := executor{opt: opt, stage: scratch.path, env: env, snapshot: actioncache.SearchSnapshotFor(ctx),
		scratch: scratch, cache: cache, outputs: new(sync.Map)}
	tasks, _ := b.configureTasks(plans)
	if err := runNativeTasks(ctx, tasks, opt.Jobs, opt.Progress); err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range p.units {
			if u.generatedDir == "" {
				continue
			}
			headers := make([][]byte, len(u.configure))
			var sums strings.Builder
			for i, config := range u.configure {
				data, err := os.ReadFile(u.generatedHeader(config))
				if err != nil {
					return err
				}
				headers[i] = data
				sums.WriteString(digest(string(data)))
			}
			// 配置键相同的探测结果仍可能随输入变化。再按内容摘要分目录，
			// 避免更新时覆盖旧命令引用的文件。
			published := *u
			key := filepath.Base(u.generatedDir)
			published.generatedDir = filepath.Join(work, "ide-generated", opt.Target, opt.Profile, key, digest(sums.String()))
			for i, config := range u.configure {
				name := published.generatedHeader(config)
				if current, err := os.ReadFile(name); err != nil || !slices.Equal(current, headers[i]) {
					if err := platform.WriteFile(name, headers[i], 0o644); err != nil {
						return err
					}
				}
			}
			u.generatedDir = published.generatedDir
			debugMaps[actioncache.StagingPath+"/g/"+key] = u.generatedDir
		}
	}
	return nil
}
