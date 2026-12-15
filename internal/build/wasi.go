package build

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/platform"
	"cpx/internal/wasirun"
)

// Publish a sidecar in the same leased generation as each module, even when
// all link actions hit. Permissions and lock changes do not require a relink.
func stageApplications(ctx context.Context, stage string, outputs []stagedProduct, plans []*plan, opt Options) ([]stagedProduct, error) {
	for _, p := range plans {
		u := p.root
		if u.kind != "bin" && u.kind != "test" {
			continue
		}
		rel, err := filepath.Rel(stage, u.output)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("invalid WASI output path %s", u.output)
		}
		name := filepath.ToSlash(rel)
		index := slices.IndexFunc(outputs, func(item stagedProduct) bool { return item.path == name })
		if index < 0 {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: no staged product for %s", name)
		}
		module := outputs[index]
		var descriptor wasirun.Manifest
		if module.artifact != nil {
			data, err := module.artifact.ReadBounded(ctx, wasirun.MaxModuleSize)
			if err != nil {
				return nil, err
			}
			descriptor, err = opt.PreparedWASI.DescribeBytes(ctx, data)
			if err != nil {
				return nil, err
			}
		} else {
			descriptor, err = opt.PreparedWASI.Describe(ctx, module.source)
			if err != nil {
				return nil, err
			}
		}
		if descriptor.Target != opt.Target {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: expected %s but linked %s", opt.Target, descriptor.Target)
		}
		if descriptor.SHA256 != module.digest {
			return nil, fmt.Errorf("INTEGRITY_FAILURE: changed WASI output %s", name)
		}
		if u.wasi != nil {
			descriptor.Permissions = *u.wasi
		}
		descriptor.BuildID = strings.TrimPrefix(u.linkKey, "sha256:")
		descriptor.Toolchain = opt.Tools.ID
		descriptor.Lock = opt.LockSHA256
		descriptor.Arguments = []string{"--target=" + opt.Tools.CompilerTarget}
		if opt.Target == platform.WASIThreadsTarget {
			descriptor.Arguments = append(descriptor.Arguments, "-pthread")
		}
		descriptor.Arguments = append(descriptor.Arguments, platform.WASILinkArgs(opt.Target)...)
		if u.cxx {
			descriptor.Arguments = append(descriptor.Arguments, "-std="+u.standard, "-fno-exceptions", "-fno-rtti")
		}
		if u.debugInfo == "none" {
			descriptor.Arguments = append(descriptor.Arguments, "-Wl,--strip-all")
		}
		raw, err := json.MarshalIndent(descriptor, "", "  ")
		if err != nil {
			return nil, err
		}
		raw = append(raw, '\n')
		outputs = append(outputs, stagedProduct{productFile: productFile{path: name + ".json", mode: exportMetadataMode(), digest: digest(string(raw))}, data: raw})
	}
	slices.SortFunc(outputs, func(a, b stagedProduct) int { return strings.Compare(a.path, b.path) })
	return outputs, nil
}
