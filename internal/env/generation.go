package env

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// variantInput 界定组件构建身份的输入范围，避免把本次二进制输出纳入自身身份。
// 公开头属于输入，即使纯头文件包没有编译动作也要参与计算。
type variantInput struct {
	Schema    int                     `json:"schema"`
	Target    string                  `json:"target"`
	Compiler  string                  `json:"compiler"`
	Toolchain string                  `json:"toolchain"`
	Component envshim.Component       `json:"component"`
	Evidence  model.ComponentEvidence `json:"evidence"`
	Headers   []ownedFile             `json:"public_headers,omitempty"`
}

// componentReceipt 分别保存构建输入身份与实际产物集合的摘要，
// 使消费方可以区分配置变化和产物变化。
type componentReceipt struct {
	BuildID        string       `json:"build_id"`
	ArtifactDigest string       `json:"artifact_sha256"`
	Inputs         variantInput `json:"inputs"`
	Files          []ownedFile  `json:"files"`
}

// componentPlan 保存组件记录及源路径、组件内路径之间的双向映射，供复制和改写消费接口共用。
type componentPlan struct {
	receipt componentReceipt
	paths   map[string]string
	sources map[string]string
}

// contentID 对结构化内容的紧凑 JSON 字节计算摘要，统一组件、文件集合和代次的身份算法。
func contentID(v any) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return envshim.Digest(body), nil
}

// componentFiles 收集组件公开头、库、运行库、许可证及模块文件，
// 检查目标重名并分开计算输入和产物的摘要。
func componentFiles(ctx context.Context, stage string, c envshim.Component, input model.ComponentEvidence, m envshim.Metadata) (componentPlan, error) {
	p := componentPlan{paths: map[string]string{}, sources: map[string]string{}}
	seen := map[string]string{}
	r := &p.receipt
	r.Inputs = variantInput{Schema: 1, Target: m.Target, Compiler: m.Toolchain.CompilerTarget, Toolchain: m.Toolchain.Digest, Component: c, Evidence: input}
	add := func(src, dst string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prior, ok := seen[strings.ToLower(dst)]; ok {
			if prior != src {
				return fmt.Errorf("ENV_MISMATCH: %s and %s both map to %s", prior, src, dst)
			}
			return nil
		}
		if !validRelative(src) || !validRelative(dst) {
			return fmt.Errorf("ENV_CORRUPT: invalid artifact %q", src)
		}
		seen[strings.ToLower(dst)] = src
		file, err := fileRecord(stage, src)
		if err != nil {
			return err
		}
		if file.Link != "" || file.Dir {
			return fmt.Errorf("ENV_CORRUPT: expected regular file %q", src)
		}
		file.Path = dst
		r.Files = append(r.Files, file)
		if strings.HasPrefix(dst, "include/") {
			r.Inputs.Headers = append(r.Inputs.Headers, file)
		}
		p.paths[src] = dst
		p.sources[dst] = src
		return nil
	}
	// 按包含目录的原先顺序分配编号，使同名头各自保留路径且不改变编译器的查找顺序。
	for i, dir := range c.Interface.IncludeDirs {
		base := fmt.Sprintf("include/%d", i)
		p.paths[dir] = base
		root := filepath.Join(stage, filepath.FromSlash(dir))
		err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			return add(path.Join(dir, filepath.ToSlash(rel)), path.Join(base, filepath.ToSlash(rel)))
		})
		if err != nil {
			return p, err
		}
	}
	for _, file := range slices.Concat([]string{c.Interface.Library, c.Interface.ImportLibrary}, c.RuntimeFiles, c.Licenses) {
		if file != "" {
			if err := add(file, file); err != nil {
				return p, err
			}
		}
	}
	for _, mod := range c.Modules {
		if err := add(mod.Source, mod.Source); err != nil {
			return p, err
		}
	}
	sortFiles(r.Files)
	sortFiles(r.Inputs.Headers)
	var err error
	if r.BuildID, err = contentID(r.Inputs); err != nil {
		return p, err
	}
	r.ArtifactDigest, err = contentID(r.Files)
	return p, err
}

// project 把组件变体投影到按包名、版本和构建标识组织的目录，
// 在安装索引中改写库、头文件和模块路径。
func (p componentPlan) project(ctx context.Context, stage, base, cache string, c *envshim.Component, mapping map[string]string) error {
	r := p.receipt
	version := cmp.Or(c.Version, "0.0.0")
	if !model.ValidName(c.Package) || !validRelative(version) || strings.Contains(version, "/") {
		return fmt.Errorf("ENV_CORRUPT: invalid package identity %q", c.Package)
	}
	prefix := path.Join(base, "pkgs", c.Package, version, r.BuildID[:20])
	c.BuildID, c.ArtifactDigest, c.Origin = r.BuildID, r.ArtifactDigest, r.Inputs.Evidence.SourceID
	c.Receipt = path.Join(prefix, "receipt.json")
	if _, err := os.Lstat(filepath.Join(stage, prefix)); !os.IsNotExist(err) {
		return fmt.Errorf("ENV_MISMATCH: variant path collision %s", prefix)
	}
	for src, dst := range p.paths {
		mapping[src] = path.Join(prefix, dst)
	}
	inputs, err := json.Marshal(r.Inputs)
	if err != nil {
		return err
	}
	variant := actioncache.Variant{BuildID: r.BuildID, ArtifactDigest: r.ArtifactDigest, Inputs: inputs, Files: r.Files}
	sources := make(map[string]string, len(r.Files))
	for name, src := range p.sources {
		sources[name] = filepath.Join(stage, filepath.FromSlash(src))
	}
	if err := actioncache.ProjectVariant(ctx, cache, filepath.Join(stage, filepath.FromSlash(prefix)), variant, sources); err != nil {
		return err
	}
	for _, dir := range c.Interface.IncludeDirs {
		if err := os.MkdirAll(filepath.Join(stage, filepath.FromSlash(prefix), filepath.FromSlash(p.paths[dir])), 0755); err != nil {
			return err
		}
	}
	rewrite := func(name string) string {
		if name == "" {
			return ""
		}
		return path.Join(prefix, p.paths[name])
	}
	c.Interface.Library = rewrite(c.Interface.Library)
	c.Interface.ImportLibrary = rewrite(c.Interface.ImportLibrary)
	// 组件记录需保留与代次无关的逻辑路径，改写安装索引之前先复制各个切片。
	remap := func(values []string) []string {
		result := slices.Clone(values)
		for i, v := range result {
			result[i] = rewrite(v)
		}
		return result
	}
	c.Interface.IncludeDirs = remap(c.Interface.IncludeDirs)
	c.Licenses = remap(c.Licenses)
	c.RuntimeFiles = remap(c.RuntimeFiles)
	c.Modules = slices.Clone(c.Modules)
	for i, v := range c.Modules {
		c.Modules[i].Source = rewrite(v.Source)
	}
	_, err = writeDocument(stage, c.Receipt, r)
	return err
}

// writeDocument 将带缩进和末尾换行的完整 JSON 字节写到指定位置，返回与磁盘内容对应的摘要。
func writeDocument(root, name string, v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	return envshim.Digest(data), platform.WriteFile(filepath.Join(root, filepath.FromSlash(name)), data, 0644)
}

// createGeneration 根据组件构建身份和产物摘要生成环境代次，再创建统一的组件索引。
// CLI、编译器入口及 CMake 读取相同字节，旧的安装路径保留一份兼容副本。
func createGeneration(ctx context.Context, stage string, m *envshim.Metadata, install *envshim.Installation, inputs map[string]model.ComponentEvidence) error {
	plans := make([]componentPlan, len(install.Components))
	var ids [][2]string
	for i, c := range install.Components {
		ev, ok := inputs[c.ID()]
		if !ok {
			return fmt.Errorf("ENV_CORRUPT: missing build inputs for %s", c.ID())
		}
		p, err := componentFiles(ctx, stage, c, ev, *m)
		if err != nil {
			return fmt.Errorf("%s: %w", c.ID(), err)
		}
		plans[i] = p
		ids = append(ids, [2]string{p.receipt.BuildID, p.receipt.ArtifactDigest})
	}
	generation, err := contentID([]any{"cpx-components-v1", m.Target, m.Toolchain.Digest, m.Profile, m.Layout, m.DirectComponents, ids})
	if err != nil {
		return err
	}
	m.Generation, install.Generation = generation, generation
	base := path.Dir(m.IndexFile())
	mapping := map[string]string{}
	for i, p := range plans {
		if err := p.project(ctx, stage, base, m.Toolchain.CacheDir, &install.Components[i], mapping); err != nil {
			return err
		}
	}
	// 所有组件的相对路径都已切换到新代次，此时才可计算最终索引摘要并更新构建记录。
	if m.InstallSHA256, err = writeDocument(stage, m.IndexFile(), install); err != nil {
		return err
	}
	if err := copyFile(filepath.Join(stage, m.IndexFile()), filepath.Join(stage, envshim.InstallFile), 0644); err != nil {
		return err
	}
	if err := rewriteReceipt(stage, m, mapping); err != nil {
		return err
	}
	_, err = envshim.LoadInstallation(stage, *m)
	return err
}
