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

	"cpx/internal/platform"
)

// FileRecord is shared by environment inventories and component receipts.
// A variant contains only regular files, never links to a writable project.
type FileRecord struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	Dir    bool   `json:"directory,omitempty"`
	Link   string `json:"symlink,omitempty"`
}

// Variant records fully discovered inputs. It cannot grant permission to use a
// binary. The resolver, toolchain and action checks precede any reuse.
type Variant struct {
	BuildID        string          `json:"build_id"`
	ArtifactDigest string          `json:"artifact_sha256"`
	Inputs         json.RawMessage `json:"inputs"`
	Files          []FileRecord    `json:"files"`
}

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

func (s store) variantPath(id string) string {
	return filepath.Join(s.dir, "variants", "sha256", id+".json")
}

const maxVariantBytes = 64 << 20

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

// ProjectVariant compares the newly resolved receipt with the existing entry
// under a per-build lock. Files in the environment are independent copies.
// Missing content can be reconstructed from the verified stage. An unexpected
// digest is an integrity failure and is never silently treated as a miss.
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

// Variants lists receipts, optionally rehashing every referenced object once.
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
