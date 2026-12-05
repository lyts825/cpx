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

// Track explicit archive pins so a files source cannot carry that field.
type sourceDocument struct {
	Source
	ArchiveSHA256 *string `toml:"sha256"`
}

func (d sourceDocument) source() (Source, error) {
	if d.ArchiveSHA256 != nil {
		if d.Kind == "files" {
			return Source{}, fmt.Errorf("source.sha256 is only allowed with source.kind = \"archive\"")
		}
		d.SHA256 = *d.ArchiveSHA256
	}
	return d.Source, nil
}

func (s Source) configured() bool {
	return s.Kind != "" || s.SHA256 != "" || s.TreeSHA256 != "" || s.PatchedTreeSHA256 != "" ||
		s.Patches != nil || s.StripComponents != 0 || s.URLs != nil || s.IncludeFiles != nil || s.Files != nil
}

// ValidateSourceDraft applies source validation before publishing an authored
// recipe. The archive and logical-tree digests may be computed by publication,
// and draft patch entries may still use local .patch filenames.
func ValidateSourceDraft(source Source) error {
	return validateSource(&source, true)
}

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

func validateSourcePath(value string, glob bool) error {
	if value == "." || path.Clean(value) != value || !utf8.ValidString(value) || len(value) > 1024 || strings.Count(value, "/") >= 64 {
		return fmt.Errorf("expected a normalized portable source path, got %q", value)
	}
	return validatePath(value, glob, false)
}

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

func foldSourcePath(value string) string {
	return strings.Map(func(r rune) rune {
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			folded = min(folded, next)
		}
		return folded
	}, value)
}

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

func validateSourceURLs(field string, values []string) error {
	for i, value := range values {
		if err := ValidateSourceURL(value); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// ValidateSourceURL checks a source URL without performing network I/O.
// Fetchers enforce the HTTPS default separately from this syntax check.
func ValidateSourceURL(value string) error {
	if validSourceURL(value) {
		return nil
	}
	// The input may contain sensitive material even in an invalid URL.
	return fmt.Errorf("expected an absolute HTTP or HTTPS URL without user information, fragments or control characters")
}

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
