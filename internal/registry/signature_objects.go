package registry

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"cpx/internal/platform"
)

// SignatureProofPath is the immutable static registry path for an envelope.
func SignatureProofPath(digest string) string {
	if !validDigest(digest) {
		return ""
	}
	return "proofs/sha256/" + digest[:2] + "/" + digest
}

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

// VerifyArtifactReceipt binds a detached proof to the original SDK receipt.
// An artifact without a detached proof can carry the envelope in the SDK.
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
