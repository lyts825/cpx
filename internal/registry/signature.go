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

// 签名格式同时用于信封版本和签名消息首行。密钥数、配方证明与回执各有独立上限。
const (
	signatureFormat = "cpx-ed25519-v1"
	maxSigningKeys  = 32
	maxPortProof    = 64 << 10
	maxReceiptSize  = 8 << 20
)

// errMetadataSignature 供刷新流程识别仅因当前信任策略或密钥变化而需要重新获取完整文档的情况。
var errMetadataSignature = errors.New("registry metadata signature invalid")

// SignatureSubject 用对象类型、仓库名和业务标识限定签名的适用范围，
// 镜像地址变化不改变签名主体。
type SignatureSubject struct {
	Kind, Registry, Identity string
}

// SignaturePolicy 记录是否强制签名、通过验签所需的不同可信密钥数和本地认可的公钥集合。
type SignaturePolicy struct {
	Required  bool
	threshold int
	keys      map[string]ed25519.PublicKey
}

// signedEnvelope 将原始负载字节与一组签名一起编码，验签无需重新序列化内部 JSON。
type signedEnvelope struct {
	Format     string           `json:"signature-format"`
	Payload    []byte           `json:"payload"`
	Signatures []signatureEntry `json:"signatures"`
}

// signatureEntry 通过公钥指纹引用签名者，验签公钥来自独立的信任策略。
type signatureEntry struct {
	KeyID string `json:"key-id"`
	Value []byte `json:"signature"`
}

// VerificationKeyID 返回原始 Ed25519 公钥字节的小写 SHA-256 指纹，
// 供信任配置与签名条目关联。
func VerificationKeyID(key ed25519.PublicKey) string { return digestBytes(key) }

// NewSignaturePolicy 构建验签策略并核对每个指纹与公钥是否匹配。
// 阈值为零时默认至少一个有效签名，强制验签时必须有可信公钥。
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

// message 按固定行顺序组合签名版本、类型、仓库、对象标识和原始负载摘要。
// 禁止标识中的控制字符破坏字段边界。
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

// SignEnvelope 为同一主体与精确负载生成多密钥签名信封。校验私钥内部一致性并拒绝重复密钥，
// 按公钥指纹排序以消除输入顺序的影响。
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

// signedSize 按 Base64 编码后的最大长度估算负载空间，
// 再为签名列表和 JSON 结构预留固定开销。
func signedSize(limit int64) int64 { return 4*((limit+2)/3) + 8192 }

// VerifyEnvelope 在策略允许时兼容历史无签名 JSON。只要声明了签名格式，
// 就必须对指定主体和可信公钥完成验证。返回值包括原始负载及其是否已签名。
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
	// 重复指纹会使整个信封无效。只有可信公钥验证成功的签名才计入阈值，未知公钥不参与计数。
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

// portSignatureSubject 将配方签名限定到指定仓库中的包、版本和修订号。
func portSignatureSubject(name string, v Version) SignatureSubject {
	return SignatureSubject{Kind: "port", Registry: name, Identity: v.id(name)}
}

// portSignaturePayload 排除会随撤回、重新签名或索引更新变化的字段，
// 仅序列化发布后应保持不变的版本内容。
func portSignaturePayload(v Version) ([]byte, error) {
	v.IndexProofSHA256, v.PortProofSHA256, v.Yanked = "", "", false
	return json.Marshal(v)
}

// SignPortMetadata 用发布者密钥将不可变的配方身份与各对象摘要绑定，
// 后续撤回操作无需重新计算配方身份。
func SignPortMetadata(name string, v Version, keys ...ed25519.PrivateKey) ([]byte, error) {
	payload, err := portSignaturePayload(v)
	if err != nil {
		return nil, err
	}
	return SignEnvelope(portSignatureSubject(name, v), payload, keys...)
}

// SignReceipt 把原始构建回执绑定到指定仓库版本的具体变体，防止同一包的不同变体混用证明。
func SignReceipt(name string, v Version, variant string, payload []byte, keys ...ed25519.PrivateKey) ([]byte, error) {
	return SignEnvelope(receiptSignatureSubject(name, v, variant), payload, keys...)
}

// receiptSignatureSubject 在完整配方标识后追加变体标识，区分同一修订下的不同构建结果。
func receiptSignatureSubject(name string, v Version, variant string) SignatureSubject {
	return SignatureSubject{Kind: "receipt", Registry: name, Identity: v.id(name) + "/" + variant}
}

// VerifyReceipt 使用仓库快照认可的密钥验证回执。
// 调用方仍需校验原始字节摘要并检查解码后的回执内容是否符合预期。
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
