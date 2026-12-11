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

	"cpx/internal/model"
	"cpx/internal/platform"
)

type compatibilityRecord struct {
	Target   string                  `json:"target"`
	Profile  string                  `json:"profile"`
	Decision string                  `json:"decision"`
	Mismatch *model.PrebuiltMismatch `json:"mismatch"`
	Hint     string                  `json:"hint"`
}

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
	key := sha256.Sum256([]byte(strings.Join([]string{target, profile, mismatch.Component}, "\x00")))
	output := filepath.Join(root, ".cpx", "compatibility", fmt.Sprintf("%x.json", key))
	_ = platform.WriteFile(output, append(body, '\n'), 0o600)
}

func readCompatibility(root, name, target, profile string) []compatibilityRecord {
	var records []compatibilityRecord
	name = strings.TrimPrefix(name, "host:")
	dir := filepath.Join(root, ".cpx", "compatibility")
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

func printCompatibility(out io.Writer, records []compatibilityRecord) error {
	for _, record := range records {
		r := record.Mismatch
		if _, err := fmt.Fprintf(out, "%s [%s %s · %s]\n  %s\n", r.Error(), record.Target, record.Profile, record.Decision, record.Hint); err != nil {
			return err
		}
	}
	return nil
}
