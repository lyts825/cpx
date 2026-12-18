package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// signedMirrorIndex 将精简镜像中的包名映射到原始签名索引的证明摘要，
// 并保留对应的仓库配置摘要。
type signedMirrorIndex struct {
	Format   int               `json:"format"`
	Config   string            `json:"config-sha256"`
	Packages map[string]string `json:"index-proofs"`
}

// signedMirrorSnapshot 读取镜像保留的版本子集并补回各包的索引证明。要求包名集合恰好匹配，
// 再按锁定快照的流程核实所有原始证明。
func (s *Store) signedMirrorSnapshot(name string) (*Snapshot, error) {
	root := filepath.Join("registries", name)
	data, err := readMetadataFile(s.local, filepath.Join(root, "signed.json"), maxSparseIndex)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var proofs signedMirrorIndex
	if err := decodeRegistryJSON(data, &proofs); err != nil || proofs.Format != 1 || !validDigest(proofs.Config) || len(proofs.Packages) == 0 {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid signed mirror references for %s", name)
	}
	data, err = readMetadataFile(s.local, filepath.Join(root, "index.json"), maxSparseIndex)
	if err != nil {
		return nil, err
	}
	var index indexDocument
	if err := decodeRegistryJSON(data, &index); err != nil || index.Format != 1 || index.Name != name || len(index.Versions) == 0 {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid signed mirror projection for %s", name)
	}
	seen := make(map[string]bool, len(proofs.Packages))
	for i := range index.Versions {
		version := &index.Versions[i]
		digest := proofs.Packages[version.Name]
		if !validDigest(digest) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: mirror package %s lacks an exact signature proof", version.id(name))
		}
		version.IndexProofSHA256 = digest
		seen[version.Name] = true
	}
	if len(seen) != len(proofs.Packages) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: signed mirror references unexpected packages")
	}
	return s.LockedSparseSnapshotWithProofs(LockRegistryReference{Name: name, SHA256: proofs.Config, Kind: SparseKind, Signed: true}, index.Versions)
}
