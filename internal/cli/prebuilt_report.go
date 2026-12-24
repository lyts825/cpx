package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// compatibilityRecord 为 explain 保留预编译不兼容的具体原因、所属目标与配置、处理决定及可执行建议。
type compatibilityRecord struct {
	Target   string                  `json:"target"`
	Profile  string                  `json:"profile"`
	Decision string                  `json:"decision"`
	Mismatch *model.PrebuiltMismatch `json:"mismatch"`
	Hint     string                  `json:"hint"`
}

// recordCompatibility 按目标、配置和组件身份记录最近一次不兼容决定。
// 诊断记录写入失败不改变原构建的成败。
func recordCompatibility(root, target, profile, decision string, err error) {
	var mismatch *model.PrebuiltMismatch
	if !errors.As(err, &mismatch) {
		return
	}
	record := compatibilityRecord{Target: target, Profile: profile, Decision: decision, Mismatch: mismatch,
		Hint: ExtractHint(err, "PREBUILT_INCOMPATIBLE")}
	body, err := json.Marshal(record)
	if err != nil {
		return
	}
	// 用空字节分隔各身份字段再散列为文件名，
	// 避免不同字段拼接后产生相同键或把组件路径带入文件名。
	key := sha256.Sum256([]byte(strings.Join([]string{target, profile, mismatch.Component}, "\x00")))
	output := filepath.Join(root, ".kaede", "compatibility", fmt.Sprintf("%x.json", key))
	_ = platform.WriteFile(output, append(body, '\n'), 0o600)
}

// readCompatibility 在本地诊断记录中按组件、包名及可选目标和配置过滤。
// 忽略超限、损坏或不可读的记录，以免影响主诊断。
func readCompatibility(root, name, target, profile string) []compatibilityRecord {
	var records []compatibilityRecord
	name = strings.TrimPrefix(name, "host:")
	dir := filepath.Join(root, ".kaede", "compatibility")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		record := compatibilityRecord{}
		if err != nil || json.Unmarshal(body, &record) != nil || record.Mismatch == nil ||
			target != "" && target != record.Target || profile != "" && profile != record.Profile {
			continue
		}
		component := strings.TrimPrefix(record.Mismatch.Component, "host:")
		identity, _, _ := strings.Cut(component, "@")
		_, short, registered := strings.Cut(identity, "/")
		if component == name || identity == name || registered && short == name ||
			strings.HasPrefix(component, name+"/") || strings.HasSuffix(component, "/"+name) {
			records = append(records, record)
		}
	}
	return records
}

// printCompatibility 在动作缓存解释后补充兼容性原因及当时采取的处理方式，
// 便于区分拒绝和源码回退。
func printCompatibility(out io.Writer, records []compatibilityRecord) error {
	for _, record := range records {
		r := record.Mismatch
		if _, err := fmt.Fprintf(out, "%s [%s %s · %s]\n  %s\n", r.Error(), record.Target, record.Profile, record.Decision, record.Hint); err != nil {
			return err
		}
	}
	return nil
}
