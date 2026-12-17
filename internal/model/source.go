package model

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sourceDocument 单独保留归档摘要字段是否出现的信息，多文件来源即使显式填写空值也应报错。
type sourceDocument struct {
	Source
	ArchiveSHA256 *string `toml:"sha256"`
}

// source 仅在来源类型允许时合并归档摘要，避免与逐文件摘要混用。
func (d sourceDocument) source() (Source, error) {
	if d.ArchiveSHA256 != nil {
		if d.Kind == "files" {
			return Source{}, fmt.Errorf("source.sha256 is only allowed with source.kind = \"archive\"")
		}
		d.SHA256 = *d.ArchiveSHA256
	}
	return d.Source, nil
}

// configured 识别不完整的来源配置，使保留字段检查也能发现单独出现的列表或摘要。
func (s Source) configured() bool {
	return s.Kind != "" || s.SHA256 != "" || s.TreeSHA256 != "" || s.PatchedTreeSHA256 != "" ||
		s.Patches != nil || s.StripComponents != 0 || s.URLs != nil || s.IncludeFiles != nil || s.Files != nil
}

// ValidateSourceDraft 校验待发布配方的源码声明。允许发布时补齐归档和树摘要，
// 补丁也可暂用配方目录中的文件名。
func ValidateSourceDraft(source Source) error {
	return validateSource(&source, true)
}

// validateSource 区分整包归档和逐文件下载的输入规则。
// 二者最终都要用目录树摘要约束还原结果，
// 随后再按草稿或已发布配方的规则检查补丁。
func validateSource(source *Source, draft bool) error {
	kind := source.Kind
	if draft && kind == "" {
		kind = "archive"
	}
	switch kind {
	case "archive":
		if source.Files != nil {
			return fmt.Errorf("source.files is only allowed with source.kind = \"files\"")
		}
		if source.StripComponents < 0 || source.StripComponents > 2 {
			return fmt.Errorf("source.strip-components must be 0, 1 or 2")
		}
		if err := validateSourcePin("source.sha256", &source.SHA256, draft); err != nil {
			return err
		}
		if err := validateSourceURLs("source.urls", source.URLs); err != nil {
			return err
		}
		if err := validateSourceGlobs(source.IncludeFiles); err != nil {
			return err
		}
	case "files":
		if source.SHA256 != "" || source.URLs != nil || source.IncludeFiles != nil || source.StripComponents != 0 {
			return fmt.Errorf("source.kind = \"files\" cannot include archive sha256, urls, include-files or nonzero strip-components")
		}
		if len(source.Files) == 0 {
			return fmt.Errorf("source.files requires at least one file")
		}
		if err := validateSourceFiles(source.Files, draft); err != nil {
			return err
		}
	default:
		return fmt.Errorf("source.kind %q is unsupported (expected archive or files)", kind)
	}
	if err := validateSourcePin("source.tree-sha256", &source.TreeSHA256, draft); err != nil {
		return err
	}
	if draft {
		return validateSourceDraftPatches(source)
	}
	return validateRecipePatches(source)
}

// validateSourcePin 只在允许缺省时接受空摘要。有效摘要统一写回小写，
// 便于按文本比较和定位对象。
func validateSourcePin(field string, digest *string, optional bool) error {
	if optional && *digest == "" {
		return nil
	}
	if !validDigest(*digest) {
		return fmt.Errorf("%s must contain 64 hexadecimal digits", field)
	}
	*digest = strings.ToLower(*digest)
	return nil
}

// validateSourcePath 限制来源路径的编码、字节长度和深度，拒绝经过清理会改变含义的路径。
func validateSourcePath(value string, glob bool) error {
	if value == "." || path.Clean(value) != value || !utf8.ValidString(value) || len(value) > 1024 || strings.Count(value, "/") >= 64 {
		return fmt.Errorf("expected a normalized portable source path, got %q", value)
	}
	return validatePath(value, glob, false)
}

// validateSourceGlobs 按跨平台路径比较规则检查包含模式，保留原始拼写用于报告冲突。
func validateSourceGlobs(patterns []string) error {
	seen := make(map[string]string, len(patterns))
	for i, pattern := range patterns {
		if err := validateSourcePath(pattern, true); err != nil {
			return fmt.Errorf("source.include-files[%d]: %w", i, err)
		}
		key := foldSourcePath(pattern)
		if prior, ok := seen[key]; ok {
			return fmt.Errorf("source.include-files[%d]: %q duplicates %q", i, pattern, prior)
		}
		seen[key] = pattern
	}
	return nil
}

// validateSourceFiles 逐个检查文件路径、摘要和下载地址。即使在草稿阶段，
// 单个文件也必须提供摘要。
func validateSourceFiles(files []SourceFile, draft bool) error {
	type entry struct {
		path string
		file bool
	}
	paths := make(map[string]entry, len(files))
	for i, file := range files {
		field := fmt.Sprintf("source.files[%d]", i)
		if err := validateSourcePath(file.Path, false); err != nil {
			return fmt.Errorf("%s.path: %w", field, err)
		}
		if err := validateSourcePin(field+".sha256", &file.SHA256, false); err != nil {
			return err
		}
		if err := validateSourceURLs(field+".urls", file.URLs); err != nil {
			return err
		}
		// 为每一级目录和文件登记身份。只有拼写完全一致的目录可以共享，
		// 同名文件、仅大小写不同的路径和文件目录冲突都要拒绝。
		for end := range len(file.Path) + 1 {
			leaf := end == len(file.Path)
			if !leaf && file.Path[end] != '/' {
				continue
			}
			prefix := file.Path[:end]
			key := foldSourcePath(prefix)
			if prior, ok := paths[key]; ok {
				if leaf || prior.file || prior.path != prefix {
					return fmt.Errorf("%s.path: %q conflicts with source path %q", field, file.Path, prior.path)
				}
				continue
			}
			paths[key] = entry{path: prefix, file: leaf}
		}
		if !draft {
			files[i].SHA256 = file.SHA256
		}
	}
	return nil
}

// foldSourcePath 在每个字符的 Unicode 简单折叠集合中取最小码点，
// 令大小写等价的路径拥有同一个键，包括不止两种写法的字符。
func foldSourcePath(value string) string {
	return strings.Map(func(r rune) rune {
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			folded = min(folded, next)
		}
		return folded
	}, value)
}

// validateSourceDraftPatches 草稿可用摘要引用已有补丁，或指定同目录的 .patch 文件，
// 不允许借文件名跳到其他目录。
func validateSourceDraftPatches(source *Source) error {
	if err := validateSourcePin("source.patched-tree-sha256", &source.PatchedTreeSHA256, true); err != nil {
		return err
	}
	for i, patch := range source.Patches {
		if validDigest(patch) {
			continue
		}
		if path.Base(patch) != patch || !strings.HasSuffix(patch, ".patch") || validateSourcePath(patch, false) != nil {
			return fmt.Errorf("source.patches[%d] must be a SHA-256 digest or local .patch filename", i)
		}
	}
	return nil
}

// validateSourceURLs 逐个检查候选地址，出错时用字段名和下标定位，避免回显原始地址。
func validateSourceURLs(field string, values []string) error {
	for i, value := range values {
		if err := ValidateSourceURL(value); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// ValidateSourceURL 只做语法检查，不访问网络。下载端另行执行默认使用 HTTPS 的传输策略。
func ValidateSourceURL(value string) error {
	if validSourceURL(value) {
		return nil
	}
	// 即使 URL 无效，也可能含有凭据，错误信息只描述要求。
	return fmt.Errorf("expected an absolute HTTP or HTTPS URL without user information, fragments or control characters")
}

// validSourceURL 同时检查原始文本与解码后的路径和查询，防止百分号编码掩盖控制字符。
func validSourceURL(value string) bool {
	if value == "" || strings.ContainsAny(value, "#\\") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || !validSourceURLHost(u) ||
		strings.ContainsFunc(u.Path, unicode.IsControl) {
		return false
	}
	query, err := url.QueryUnescape(u.RawQuery)
	return err == nil && !strings.ContainsFunc(query, unicode.IsControl)
}

// validSourceURLHost 检查主机名和显式端口。方括号只允许不带区域标识的 IPv6 地址，
// 普通主机名按点分隔后逐段检查。
func validSourceURLHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is6() && address.Zone() == ""
	}
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
			strings.ContainsFunc(label, func(r rune) bool {
				return r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
			}) {
			return false
		}
	}
	return true
}
