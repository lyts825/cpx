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

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
)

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

func (b executor) configureKey(p *plan, u *unit) string {
	// This key groups identical configurations in one invocation and gives
	// their generated files a stable logical directory for all downstream keys.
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
