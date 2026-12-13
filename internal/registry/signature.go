package registry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	signatureFormat = "cpx-ed25519-v1"
	maxSigningKeys  = 32
	maxPortProof    = 64 << 10
	maxReceiptSize  = 8 << 20
)

var errMetadataSignature = errors.New("registry metadata signature invalid")

// SignatureSubject identifies the object independent of its transport URL.
type SignatureSubject struct {
	Kind, Registry, Identity string
}

type SignaturePolicy struct {
	Required  bool
	threshold int
	keys      map[string]ed25519.PublicKey
}

type signedEnvelope struct {
	Format     string           `json:"signature-format"`
	Payload    []byte           `json:"payload"`
	Signatures []signatureEntry `json:"signatures"`
}

type signatureEntry struct {
	KeyID string `json:"key-id"`
	Value []byte `json:"signature"`
}

// VerificationKeyID is the lowercase SHA-256 fingerprint of a raw public key.
func VerificationKeyID(key ed25519.PublicKey) string { return digestBytes(key) }

func NewSignaturePolicy(required bool, threshold int, encoded map[string]string) (SignaturePolicy, error) {
	keys := make(map[string]ed25519.PublicKey, len(encoded))
	if len(encoded) > maxSigningKeys || threshold < 0 || threshold > len(encoded) || required && len(encoded) == 0 {
		return SignaturePolicy{}, fmt.Errorf("invalid signing keys or signature threshold")
	}
	if threshold == 0 {
		threshold = 1
	}
	for id, value := range encoded {
		if len(value) != base64.StdEncoding.EncodedLen(ed25519.PublicKeySize) {
			return SignaturePolicy{}, fmt.Errorf("trusted-keys must map SHA-256 fingerprints to base64 Ed25519 public keys")
		}
		key, err := base64.StdEncoding.Strict().DecodeString(value)
		if err != nil || len(key) != ed25519.PublicKeySize || id != VerificationKeyID(key) {
			return SignaturePolicy{}, fmt.Errorf("trusted-keys must map SHA-256 fingerprints to base64 Ed25519 public keys")
		}
		keys[id] = key
	}
	return SignaturePolicy{Required: required, threshold: threshold, keys: keys}, nil
}

func (s SignatureSubject) message(payload []byte) ([]byte, error) {
	switch s.Kind {
	case "config", "index", "port", "receipt", "release":
	default:
		return nil, fmt.Errorf("unsupported signature subject kind")
	}
	if !isRegistryName(s.Registry) || s.Identity == "" || strings.ContainsFunc(s.Identity, func(r rune) bool { return r < 32 || r == 127 }) {
		return nil, fmt.Errorf("invalid signature subject")
	}
	return []byte(strings.Join([]string{signatureFormat, s.Kind, s.Registry, s.Identity, digestBytes(payload)}, "\n")), nil
}

// SignEnvelope signs the exact payload bytes, scoped to their registry, kind and identity.
func SignEnvelope(subject SignatureSubject, payload []byte, keys ...ed25519.PrivateKey) ([]byte, error) {
	if len(payload) == 0 || len(keys) == 0 || len(keys) > maxSigningKeys {
		return nil, fmt.Errorf("expected a payload and signing keys")
	}
	message, err := subject.message(payload)
	if err != nil {
		return nil, err
	}
	envelope := signedEnvelope{Format: signatureFormat, Payload: payload}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if len(key) != ed25519.PrivateKeySize || !bytes.Equal(key, ed25519.NewKeyFromSeed(key.Seed())) {
			return nil, fmt.Errorf("invalid Ed25519 private key")
		}
		id := VerificationKeyID(key.Public().(ed25519.PublicKey))
		if seen[id] {
			return nil, fmt.Errorf("duplicate signing key")
		}
		seen[id] = true
		envelope.Signatures = append(envelope.Signatures, signatureEntry{KeyID: id, Value: ed25519.Sign(key, message)})
	}
	slices.SortFunc(envelope.Signatures, func(a, b signatureEntry) int { return strings.Compare(a.KeyID, b.KeyID) })
	return json.Marshal(envelope)
}

func signedSize(limit int64) int64 { return 4*((limit+2)/3) + 8192 }

// VerifyEnvelope accepts unsigned historical documents when permitted by policy.
// Signed documents must always be validated against the supplied trust roots.
func VerifyEnvelope(subject SignatureSubject, data []byte, policy SignaturePolicy, maxPayload int64) ([]byte, bool, error) {
	if int64(len(data)) > signedSize(maxPayload) {
		return nil, false, fmt.Errorf("signature envelope exceeds the size limit")
	}
	var header struct {
		Format json.RawMessage `json:"signature-format"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return nil, false, fmt.Errorf("invalid signature envelope or unsigned JSON payload")
	}
	if len(header.Format) == 0 {
		if policy.Required {
			return nil, false, fmt.Errorf("required Ed25519 signature is missing")
		}
		if int64(len(data)) > maxPayload {
			return nil, false, fmt.Errorf("unsigned metadata exceeds the size limit")
		}
		return data, false, nil
	}
	var envelope signedEnvelope
	if err := decodeRegistryJSON(data, &envelope); err != nil || envelope.Format != signatureFormat ||
		len(envelope.Payload) == 0 || int64(len(envelope.Payload)) > maxPayload ||
		len(envelope.Signatures) == 0 || len(envelope.Signatures) > maxSigningKeys {
		return nil, false, fmt.Errorf("malformed Ed25519 signature envelope")
	}
	if len(policy.keys) == 0 {
		return nil, false, fmt.Errorf("no trusted Ed25519 keys for registry %s", subject.Registry)
	}
	message, err := subject.message(envelope.Payload)
	if err != nil {
		return nil, false, err
	}
	valid := 0
	seen := make(map[string]bool, len(envelope.Signatures))
	for _, entry := range envelope.Signatures {
		if !validDigest(entry.KeyID) || seen[entry.KeyID] || len(entry.Value) != ed25519.SignatureSize {
			return nil, false, fmt.Errorf("malformed or duplicate Ed25519 signature")
		}
		seen[entry.KeyID] = true
		if key := policy.keys[entry.KeyID]; key != nil && ed25519.Verify(key, message, entry.Value) {
			valid++
		}
	}
	if valid < max(1, policy.threshold) {
		return nil, false, fmt.Errorf("Ed25519 signature threshold was not met")
	}
	return envelope.Payload, true, nil
}

func portSignatureSubject(name string, v Version) SignatureSubject {
	return SignatureSubject{Kind: "port", Registry: name, Identity: v.id(name)}
}

func portSignaturePayload(v Version) ([]byte, error) {
	v.IndexProofSHA256, v.PortProofSHA256, v.Yanked = "", "", false
	return json.Marshal(v)
}

// SignPortMetadata binds immutable recipe identity and object digests to a publisher.
func SignPortMetadata(name string, v Version, keys ...ed25519.PrivateKey) ([]byte, error) {
	payload, err := portSignaturePayload(v)
	if err != nil {
		return nil, err
	}
	return SignEnvelope(portSignatureSubject(name, v), payload, keys...)
}

// SignReceipt binds an exact build receipt to a registry package variant.
func SignReceipt(name string, v Version, variant string, payload []byte, keys ...ed25519.PrivateKey) ([]byte, error) {
	return SignEnvelope(receiptSignatureSubject(name, v, variant), payload, keys...)
}

func receiptSignatureSubject(name string, v Version, variant string) SignatureSubject {
	return SignatureSubject{Kind: "receipt", Registry: name, Identity: v.id(name) + "/" + variant}
}

// VerifyReceipt authenticates a receipt with the keys delegated by the registry.
// The caller verifies the raw digest and validates the decoded receipt contents.
func (r *Recipe) VerifyReceipt(variant string, data []byte) ([]byte, error) {
	if r == nil || r.snapshot == nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: receipt has no registry provenance")
	}
	subject := receiptSignatureSubject(r.snapshot.Name, r.version, variant)
	payload, _, err := VerifyEnvelope(subject, data, r.snapshot.signatures, maxReceiptSize)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", subject.Identity, err)
	}
	return payload, nil
}
