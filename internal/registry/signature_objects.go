package registry

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"kaede/internal/platform"
)

// SignatureProofPath 将有效摘要转换成不可变签名信封的分片路径，格式无效时返回空串。
func SignatureProofPath(digest string) string {
	if !validDigest(digest) {
		return ""
	}
	return "proofs/sha256/" + digest[:2] + "/" + digest
}

// signatureProof 按确切摘要读取或获取签名证明，先核对长度和内容摘要，
// 再调用 check 验证业务主体、签名及负载。缓存命中也不能跳过检查。
func (s *Store) signatureProof(name, digest string, limit int64, check func([]byte) error) ([]byte, error) {
	path := SignatureProofPath(digest)
	if path == "" {
		return nil, fmt.Errorf("LOCK_INVALID: invalid signature proof SHA-256")
	}
	dest := filepath.Join(s.cache, "proofs", digest)
	var data []byte
	verify := func(dir string) error {
		var err error
		data, err = readMetadataFile(dir, "body", limit)
		if err != nil {
			return err
		}
		if digestBytes(data) != digest {
			return fmt.Errorf("signature proof SHA-256 mismatch")
		}
		return check(data)
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return data, err
	}
	owner := "registry " + name
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(name, "proofs", owner, "signature proof", digest, path, []string{path}, nil, limit, false, filepath.Join(stage, "body"))
	}, platform.RemoveAll)
	return data, err
}

// rememberSignatureProof 将已取得的签名文档按原始字节摘要保存在独立对象目录，
// 方便锁定重放和离线导出。
func (s *Store) rememberSignatureProof(body []byte) error {
	digest := digestBytes(body)
	dest := filepath.Join(s.cache, "proofs", digest)
	verify := func(dir string) error {
		data, err := readMetadataFile(dir, "body", int64(len(body)))
		if err == nil && digestBytes(data) != digest {
			err = fmt.Errorf("signature proof SHA-256 mismatch")
		}
		return err
	}
	return publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return os.WriteFile(filepath.Join(stage, "body"), body, 0o644)
	}, platform.RemoveAll)
}

// verifyPortSignature 如有配方证明则必须完成验签，
// 并将签名负载与去除可变字段的版本记录逐项比对。没有证明时遵循快照的强制验签策略。
func (s *Snapshot) verifyPortSignature(version Version) error {
	if version.PortProofSHA256 == "" {
		if s.signatures.Required {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: required recipe signature proof is missing")
		}
		return nil
	}
	policy := s.signatures
	policy.Required = true
	_, err := s.store.signatureProof(s.Name, version.PortProofSHA256, signedSize(maxPortProof), func(body []byte) error {
		payload, _, err := VerifyEnvelope(portSignatureSubject(s.Name, version), body, policy, maxPortProof)
		if err != nil {
			return err
		}
		var signed Version
		if err := decodeRegistryJSON(payload, &signed); err != nil {
			return err
		}
		expected := version
		expected.PortProofSHA256, expected.IndexProofSHA256, expected.Yanked = "", "", false
		if signed != expected {
			return fmt.Errorf("signed recipe metadata differs from its index entry")
		}
		return nil
	})
	return err
}

// VerifyArtifactReceipt 独立证明必须签署 SDK 中原始回执的确切字节。未指定独立证明时，
// 允许直接从 SDK 回执中读取签名信封。
func (r *Recipe) VerifyArtifactReceipt(variant, proofDigest string, data []byte) ([]byte, error) {
	if proofDigest == "" {
		return r.VerifyReceipt(variant, data)
	}
	if r == nil || r.snapshot == nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: receipt proof has no registry provenance")
	}
	snapshot := r.snapshot
	policy := snapshot.signatures
	policy.Required = true
	subject := receiptSignatureSubject(snapshot.Name, r.version, variant)
	_, err := snapshot.store.signatureProof(snapshot.Name, proofDigest, signedSize(maxReceiptSize), func(body []byte) error {
		payload, _, err := VerifyEnvelope(subject, body, policy, maxReceiptSize)
		if err != nil {
			return err
		}
		if !bytes.Equal(payload, data) {
			return fmt.Errorf("detached signature has a different prebuilt receipt")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

// stageSignatureProof 按摘要将缓存中的证明复制到离线暂存区，写入前复核摘要，
// 同一路径在本次导出中只写一次。
func (s *Store) stageSignatureProof(ctx context.Context, stage, digest string, staged map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := SignatureProofPath(digest)
	if path == "" {
		return fmt.Errorf("LOCK_INVALID: invalid signature proof SHA-256")
	}
	if staged[path] {
		return nil
	}
	body, err := readMetadataFile(filepath.Join(s.cache, "proofs", digest), "body", signedSize(maxSparseIndex))
	if err != nil {
		return err
	}
	if digestBytes(body) != digest {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: signature proof SHA-256 mismatch")
	}
	if err := platform.WriteFile(filepath.Join(stage, filepath.FromSlash(path)), body, 0o644); err != nil {
		return err
	}
	staged[path] = true
	return nil
}
