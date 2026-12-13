package model

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

// RegistryRevision accepts exactly one immutable recipe revision, with
// neither version constraints nor an implicit latest revision.
func RegistryRevision(spec string) (name, version string, revision int, ok bool) {
	name, tail, at := strings.Cut(spec, "@")
	version, raw, hash := strings.Cut(tail, "#")
	if !at || !hash || !ValidName(name) {
		return "", "", 0, false
	}
	revision, err := strconv.Atoi(raw)
	if err != nil || revision <= 0 || strconv.Itoa(revision) != raw {
		return "", "", 0, false
	}
	if _, err := semver.StrictNewVersion(version); err != nil {
		return "", "", 0, false
	}
	return name, version, revision, true
}

// Revocations are an out-of-band consumer policy. A registry, a project
// manifest, and even a previously signed lock cannot override the policy.
type Revocations map[string]string

func LoadRevocations() (Revocations, error) {
	path := os.Getenv("CPX_REVOCATIONS")
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("CONFIG_INVALID: CPX_REVOCATIONS requires an absolute path")
	}
	const maxBytes = 1 << 20
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return nil, fmt.Errorf("CONFIG_INVALID: CPX_REVOCATIONS requires a regular file up to 1 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("CONFIG_INVALID: cannot open CPX_REVOCATIONS: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	var policy struct {
		Format  int         `toml:"format"`
		Revoked Revocations `toml:"revoked"`
	}
	if err != nil || int64(len(data)) != st.Size() || toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&policy) != nil || policy.Format != 1 || policy.Revoked == nil {
		return nil, fmt.Errorf("CONFIG_INVALID: CPX_REVOCATIONS requires format = 1 and [revoked]")
	}
	for id, reason := range policy.Revoked {
		registry, spec, found := strings.Cut(id, "/")
		_, _, _, ok := RegistryRevision(spec)
		if !found || !ValidName(registry) || !ok || strings.TrimSpace(reason) == "" || len(reason) > 512 || strings.ContainsFunc(reason, unicode.IsControl) {
			return nil, fmt.Errorf("CONFIG_INVALID: invalid CPX_REVOCATIONS entry %q", id)
		}
	}
	return policy.Revoked, nil
}

func (r Revocations) Check(id string) error {
	if reason, ok := r[id]; ok {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s 已被本机策略撤销（%s），请显式升级依赖并重建环境", id, reason)
	}
	return nil
}
