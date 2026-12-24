package build

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// ideGeneratorAction 描述 IDE 中可追溯的一次生成操作，
// 记录声明、命中依据或不能复用的原因以及实际输入输出。
type ideGeneratorAction struct {
	Format      int                `json:"format"`
	Kind        string             `json:"kind"`
	Name        string             `json:"name"`
	Target      string             `json:"target"`
	Profile     string             `json:"profile"`
	ToolID      string             `json:"tool_id"`
	ActionKey   string             `json:"action_key,omitempty"`
	Uncached    string             `json:"uncached_reason,omitempty"`
	Declaration model.Generator    `json:"declaration"`
	Settings    map[string]string  `json:"settings,omitempty"`
	Inputs      []ideGeneratorFile `json:"inputs,omitempty"`
	Outputs     []ideGeneratorFile `json:"outputs"`
}

// ideGeneratorFile 同时保存文件内容身份和可用路径，
// 临时工具在本次构建结束后仅凭逻辑身份追溯。
type ideGeneratorFile struct {
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	LogicalPath string `json:"logical_path,omitempty"`
	SHA256      string `json:"sha256"`
}

// recordIDEGenerator 从执行过的动作提取生成器记录，
// 按声明顺序列出已固定到生成目录的输出及其摘要。
func recordIDEGenerator(a actioncache.Action, result actioncache.Result, declaration model.Generator,
	root actioncache.ImmutableRoot, outputs map[string][]byte) (*ideGeneratorAction, error) {
	record := &ideGeneratorAction{Format: 1, Kind: a.Kind, Name: a.Name, Target: a.Target, Profile: a.Profile,
		ToolID: a.ToolID, ActionKey: result.Key, Uncached: a.UncachedReason, Declaration: declaration,
		Settings: make(map[string]string, len(a.Settings))}
	for _, setting := range a.Settings {
		if setting.Name != "generate.declaration" {
			record.Settings[setting.Name] = setting.Value
		}
	}
	for _, input := range a.Inputs {
		file := ideGeneratorFile{Kind: input.Kind, Path: input.Path, LogicalPath: input.LogicalPath, SHA256: input.ExpectedSHA256}
		if input.Kind == "generator-tool" {
			// 宿主程序仅在本次构建的暂存区中有效。保留其内容摘要并去掉随后会失效的物理路径。
			checksum, _, err := readProduct(input.Path)
			if err != nil {
				return nil, fmt.Errorf("record generator tool input: %w", err)
			}
			file.Path, file.SHA256 = "", checksum
		}
		record.Inputs = append(record.Inputs, file)
	}
	for _, name := range declaration.Outputs {
		record.Outputs = append(record.Outputs, ideGeneratorFile{Kind: "generator-output",
			Path: filepath.Join(root.Path, filepath.FromSlash(name)), LogicalPath: path.Join(root.LogicalPath, name), SHA256: digest(string(outputs[name]))})
	}
	return record, nil
}

// ideGeneratorCommands 按记录内容去重并写出生成器描述文件，
// 为每个输出关联一条可重新同步的 IDE 命令。
func ideGeneratorCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			for _, group := range u.generatedGroups {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if group.ide == nil {
					continue
				}
				data, err := json.MarshalIndent(group.ide, "", "  ")
				if err != nil {
					return nil, err
				}
				file := filepath.Join(work, "ide-generators", digest(string(data))+".json")
				if seen[file] {
					continue
				}
				seen[file] = true
				if err := platform.WriteFile(file, append(data, '\n'), 0o644); err != nil {
					return nil, err
				}
				args := generatorIDEReplay(opt, p)
				for _, output := range group.ide.Outputs {
					commands = append(commands, compileCommand{Directory: opt.Root, File: file, Output: output.Path, Arguments: args})
				}
			}
		}
	}
	return commands, nil
}

// generatorIDEReplay 优先沿用调用方提供的同步命令。缺省时从根目标和配置重建，
// 并保留原生工具授权选择。
func generatorIDEReplay(opt Options, p *plan) []string {
	if len(opt.IDEReplay) != 0 {
		return opt.IDEReplay
	}
	args := []string{"kaede", "sync", p.root.pkg + "/" + p.root.name, "--ide-only",
		"--project", opt.Root, "--target", opt.Target, "--profile", opt.Profile, "--cache-dir", opt.CacheDir}
	if opt.AllowNativeTools {
		args = append(args, "--allow-native-tools")
	}
	return args
}
