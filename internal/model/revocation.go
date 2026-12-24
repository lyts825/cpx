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

// RegistryRevision 只接受精确的 包名@版本#修订号 写法。修订号必须是规范的正整数，
// 不允许版本范围或隐式选择最新修订。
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

// Revocations 保存本机独立指定的撤销原因。
// 注册表、工程清单和先前签名的锁文件都不能覆盖此策略。
type Revocations map[string]string

// LoadRevocations 从 KAEDE_REVOCATIONS 指定的绝对路径读取有大小限制的撤销表。
// 未设置时不启用，已指定但无法完整读取或校验时必须报告错误。
func LoadRevocations() (Revocations, error) {
	path := os.Getenv("KAEDE_REVOCATIONS")
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires an absolute path")
	}
	const maxBytes = 1 << 20
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires a regular file up to 1 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("CONFIG_INVALID: cannot open KAEDE_REVOCATIONS: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	var policy struct {
		Format  int         `toml:"format"`
		Revoked Revocations `toml:"revoked"`
	}
	if err != nil || int64(len(data)) != st.Size() || toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&policy) != nil || policy.Format != 1 || policy.Revoked == nil {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires format = 1 and [revoked]")
	}
	for id, reason := range policy.Revoked {
		registry, spec, found := strings.Cut(id, "/")
		_, _, _, ok := RegistryRevision(spec)
		if !found || !ValidName(registry) || !ok || strings.TrimSpace(reason) == "" || len(reason) > 512 || strings.ContainsFunc(reason, unicode.IsControl) {
			return nil, fmt.Errorf("CONFIG_INVALID: invalid KAEDE_REVOCATIONS entry %q", id)
		}
	}
	return policy.Revoked, nil
}

// Check 按包含注册表名的完整修订标识检查撤销状态，命中时返回策略中记录的原因。
func (r Revocations) Check(id string) error {
	if reason, ok := r[id]; ok {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s 已被本机策略撤销（%s），请显式升级依赖并重建环境", id, reason)
	}
	return nil
}
