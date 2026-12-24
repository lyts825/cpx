package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"kaede/internal/platform"
)

// FileRecord 是环境清单和组件凭据共用的文件记录。组件变体只允许普通文件，
// 不能通过目录项或符号链接引用可写的工程文件。
type FileRecord struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	Dir    bool   `json:"directory,omitempty"`
	Link   string `json:"symlink,omitempty"`
}

// Variant 保存输入已完全确定的组件构建记录。它只能说明输入与文件的对应关系，
// 消费方仍须先验证依赖选择、工具链和各构建动作。
type Variant struct {
	BuildID        string          `json:"build_id"`
	ArtifactDigest string          `json:"artifact_sha256"`
	Inputs         json.RawMessage `json:"inputs"`
	Files          []FileRecord    `json:"files"`
}

// VariantInfo 面向列表和验证命令汇总变体的来源、平台与体积。
// Verified 标明是否要求逐个复核内容对象。
type VariantInfo struct {
	BuildID        string `json:"build_id"`
	ArtifactDigest string `json:"artifact_sha256"`
	Component      string `json:"component"`
	Origin         string `json:"source_id"`
	Target         string `json:"target"`
	Toolchain      string `json:"toolchain"`
	Prebuilt       string `json:"prebuilt_sha256,omitempty"`
	Files          int    `json:"files"`
	Bytes          int64  `json:"bytes"`
	Verified       bool   `json:"verified"`
}

// variantFields 从输入凭据中提取管理缓存需要的字段，原始 Inputs 仍完整参与构建标识的计算。
type variantFields struct {
	Schema            int
	Target, Toolchain string
	Component         struct {
		Package   string
		Interface struct{ Name string }
	}
	Evidence struct {
		Source   string `json:"source_id"`
		Prebuilt string `json:"prebuilt_sha256"`
		Actions  []struct{ Key string }
	}
}

// validate 分别从输入和输出文件列表重算构建标识与产物摘要。
// 文件名须严格递增且能在当前主机安全定位，防止重复路径、目录穿越或链接混入组件。
func (v Variant) validate(id string) (variantFields, error) {
	var inputs variantFields
	body, err := json.Marshal(v.Inputs)
	files, encodeErr := json.Marshal(v.Files)
	if !validDigest(digestPrefix+id) || v.BuildID != id || err != nil || encodeErr != nil ||
		bytesDigest(body) != digestPrefix+id || bytesDigest(files) != digestPrefix+v.ArtifactDigest ||
		json.Unmarshal(body, &inputs) != nil || inputs.Schema != 1 || inputs.Target == "" || inputs.Component.Package == "" || inputs.Component.Interface.Name == "" {
		return inputs, fmt.Errorf("INTEGRITY_FAILURE: invalid component receipt %q", id)
	}
	previous := ""
	for _, file := range v.Files {
		name := file.Path
		if name <= previous || name == "." || name != path.Clean(name) || strings.ContainsAny(name, ":\\\x00") || !filepath.IsLocal(filepath.FromSlash(name)) ||
			file.Link != "" || file.Dir || file.Mode&^0777 != 0 || file.Size < 0 || !validDigest(digestPrefix+file.SHA256) {
			return inputs, fmt.Errorf("INTEGRITY_FAILURE: invalid component file %q", name)
		}
		previous = name
	}
	return inputs, nil
}

// variantPath 按输入计算出的构建标识定位组件凭据，实际文件内容由各自的摘要定位。
func (s store) variantPath(id string) string {
	return filepath.Join(s.dir, "variants", "sha256", id+".json")
}

// maxVariantBytes 同时限制组件变体收据的读写长度，避免写出缓存端无法再次加载的记录。
const maxVariantBytes = 64 << 20

// readVariant 对有大小限制的普通文件做严格 JSON 解码，并检查尾部没有其他值，
// 最后复核凭据和路径。
func (s store) readVariant(id string) (Variant, variantFields, error) {
	var v Variant
	var fields variantFields
	name := s.variantPath(id)
	st, err := os.Lstat(name)
	if err != nil {
		return v, fields, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxVariantBytes {
		return v, fields, fmt.Errorf("INTEGRITY_FAILURE: invalid variant index %s", id)
	}
	f, err := os.Open(name)
	if err != nil {
		return v, fields, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, maxVariantBytes+1))
	dec.DisallowUnknownFields()
	if dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF {
		return v, fields, fmt.Errorf("INTEGRITY_FAILURE: invalid variant index %s", id)
	}
	fields, err = v.validate(id)
	return v, fields, err
}

// ProjectVariant 在同一构建标识的独占锁内比对已有凭据。
// 缺失内容可以由已验证的暂存文件补齐，
// 现有内容的摘要与预期不符时必须报错。环境中只安装独立副本。
func ProjectVariant(ctx context.Context, cache, dest string, v Variant, sources map[string]string) (resultErr error) {
	if _, err := v.validate(v.BuildID); err != nil {
		return err
	}
	s := store{cache}
	lease, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lease()) }()
	unlock, err := s.lock(ctx, fingerprint("cpx.variant.v1", v.BuildID))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	index := s.variantPath(v.BuildID)
	old, _, err := s.readVariant(v.BuildID)
	hit := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// 同一份完整输入只能对应一份产物清单。不同结果可能意味着遗漏了输入或出现非确定性构建。
	if hit && old.ArtifactDigest != v.ArtifactDigest {
		return fmt.Errorf("INTEGRITY_FAILURE: build %s produced different artifacts (%s and %s)", v.BuildID, old.ArtifactDigest, v.ArtifactDigest)
	}
	for _, file := range v.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		digest := digestPrefix + file.SHA256
		stored := s.objectPath(digest)
		info, err := os.Lstat(stored)
		if errors.Is(err, os.ErrNotExist) {
			if err := copyFile(sources[file.Path], stored, 0644, digest); err != nil {
				return fmt.Errorf("INTEGRITY_FAILURE: store %s: %w", file.Path, err)
			}
		} else if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return fmt.Errorf("INTEGRITY_FAILURE: invalid cached object %s for %s", digest, file.Path)
		}
		output := filepath.Join(dest, filepath.FromSlash(file.Path))
		if err := copyFile(stored, output, fs.FileMode(file.Mode), digest); err != nil {
			if !verifiedFile(stored, digest) {
				return fmt.Errorf("INTEGRITY_FAILURE: cached object %s for %s: %w", digest, file.Path, err)
			}
			return err
		}
	}
	// 命中时只刷新凭据时间，保留原始内容，供按使用时间回收的逻辑判断。
	if hit {
		now := time.Now()
		return os.Chtimes(index, now, now)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data)+1 > maxVariantBytes {
		return fmt.Errorf("CACHE_FAILED: variant receipt exceeds %d bytes", maxVariantBytes)
	}
	return platform.WriteFile(index, append(data, '\n'), 0644)
}

// walkVariants 仅遍历索引目录下符合摘要命名规则的普通文件，逐个验证凭据后再交给访问者。
func (s store) walkVariants(ctx context.Context, visit func(Variant, variantFields, fs.DirEntry) error) error {
	dir := filepath.Join(s.dir, "variants", "sha256")
	return walkFiles(dir, func(name string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if filepath.Dir(name) != dir || !isMappingName(d.Name()) {
			return nil
		}
		id := strings.TrimSuffix(d.Name(), ".json")
		v, fields, err := s.readVariant(id)
		if err != nil {
			return err
		}
		return visit(v, fields, d)
	})
}

// Variants 在共享锁内列出组件凭据。开启内容验证后，
// 相同摘要即使被多个变体引用也只需计算一次。
func Variants(ctx context.Context, cache string, verify bool) (result []VariantInfo, resultErr error) {
	s := store{cache}
	lease, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, lease()) }()
	result = []VariantInfo{}
	checked := map[string]bool{}
	err = s.walkVariants(ctx, func(v Variant, f variantFields, _ fs.DirEntry) error {
		info := VariantInfo{BuildID: v.BuildID, ArtifactDigest: v.ArtifactDigest, Component: f.Component.Package + "/" + f.Component.Interface.Name, Origin: f.Evidence.Source, Target: f.Target, Toolchain: f.Toolchain, Prebuilt: f.Evidence.Prebuilt, Files: len(v.Files), Verified: verify}
		for _, file := range v.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			info.Bytes += file.Size
			if verify && !checked[file.SHA256] {
				digest := digestPrefix + file.SHA256
				if !verifiedFile(s.objectPath(digest), digest) {
					return fmt.Errorf("INTEGRITY_FAILURE: variant %s, file %s, expected %s", v.BuildID, file.Path, digest)
				}
				checked[file.SHA256] = true
			}
		}
		result = append(result, info)
		return nil
	})
	return result, err
}
