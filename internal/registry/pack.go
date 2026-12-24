package registry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// PackOptions 指定发布到静态稀疏仓库的本地配方、源码、预编译产物、目录和可选签名密钥位置。
type PackOptions struct {
	Directory, Source, ArtifactsDir string
	RegistryDir, RegistryName       string
	SignKey                         string
}

// PackPublication 在公共发布结果上补充镜像路径、单包索引摘要、签名公钥指纹及本次收录的变体信息。
type PackPublication struct {
	Publication
	Path        string         `json:"path"`
	IndexSHA256 string         `json:"index-sha256"`
	SigningKey  string         `json:"signing-key,omitempty"`
	Artifacts   []PackArtifact `json:"artifacts,omitempty"`
}

// PackArtifact 分别记录构建变体、SDK 归档、展开后的目录树、构建回执和可选分离证明的摘要。
type PackArtifact struct {
	Variant            string `json:"variant"`
	SHA256             string `json:"sha256"`
	TreeSHA256         string `json:"tree-sha256"`
	ReceiptSHA256      string `json:"receipt-sha256"`
	ReceiptProofSHA256 string `json:"receipt-proof-sha256,omitempty"`
}

// sparsePack 在一次稀疏发布中维护仓库名、发布者身份、验签策略和待写入的回执证明。
type sparsePack struct {
	options       PackOptions
	key           ed25519.PrivateKey
	keyID         string
	trusted       map[string]string
	policy        SignaturePolicy
	name          string
	receiptProofs [][]byte
}

// PackPort 从本地输入生成并发布一份已验证的不可变修订。处理在临时副本中完成，
// 调用结束后清理工作目录与本次读取的私钥。
func PackPort(ctx context.Context, options PackOptions) (_ PackPublication, resultErr error) {
	if options.RegistryDir == "" || options.Directory == "" {
		return PackPublication{}, fmt.Errorf("USAGE: packing a port requires a recipe and --registry-dir or KAEDE_REGISTRY_DIR")
	}
	if options.RegistryName != "" && !isRegistryName(options.RegistryName) {
		return PackPublication{}, fmt.Errorf("USAGE: invalid registry name %q", options.RegistryName)
	}
	mirror, err := offlineDestination(options.RegistryDir, nil)
	if err != nil {
		return PackPublication{}, err
	}
	work, err := os.MkdirTemp("", "cpx-pack-port-")
	if err != nil {
		return PackPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(work)) }()
	inputs := []string{options.Directory, options.Source, options.ArtifactsDir}
	if err := checkAuthorPaths(work, mirror, inputs...); err != nil {
		return PackPublication{}, err
	}
	pack := sparsePack{options: options, name: options.RegistryName}
	if err := pack.loadSigningKey(mirror, inputs); err != nil {
		return PackPublication{}, err
	}
	defer clear(pack.key)
	if err := ctx.Err(); err != nil {
		return PackPublication{}, err
	}
	return pack.publish(ctx, mirror, work)
}

// loadSigningKey 解析独立于镜像和打包输入的 PKCS#8 PEM 私钥。仅接受一把 Ed25519 密钥，
// 并由配套公钥建立校验已有仓库所用的策略。
func (p *sparsePack) loadSigningKey(mirror string, inputs []string) error {
	if p.options.SignKey == "" {
		return nil
	}
	keyName, err := filepath.Abs(p.options.SignKey)
	if err != nil {
		return err
	}
	keyPath, err := platform.CanonicalPath(keyName)
	if err != nil {
		return err
	}
	for _, input := range append([]string{mirror}, inputs...) {
		if input == "" {
			continue
		}
		protected, err := canonicalMissingPath(input)
		if err != nil {
			return err
		}
		if offlinePathWithin(protected, keyPath) {
			return fmt.Errorf("USAGE: the signing key must be outside the registry and packaged inputs")
		}
	}
	data, err := boundedPatchFile(filepath.Dir(keyName), filepath.Base(keyName), 16<<10)
	if err != nil {
		return err
	}
	defer clear(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return fmt.Errorf("CONFIG_INVALID: --sign-key requires one PKCS#8 PEM Ed25519 private key")
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok {
		return fmt.Errorf("CONFIG_INVALID: --sign-key requires a valid Ed25519 private key")
	}
	public := key.Public().(ed25519.PublicKey)
	p.key, p.keyID = key, VerificationKeyID(public)
	p.trusted = map[string]string{p.keyID: base64.StdEncoding.EncodeToString(public)}
	p.policy, err = NewSignaturePolicy(true, 1, p.trusted)
	return err
}

// verifyAuthorLicense 在应用覆盖和补丁后的源码视图中核实许可内容。
// 未指定路径时只查找根目录下的常见许可文件名，空白文件不能通过检查。
func verifyAuthorLicense(edit *sourceEdits, declared string) error {
	names := []string{declared}
	if declared == "" {
		names = slices.DeleteFunc(edit.logical.names(), func(name string) bool {
			base, _, _ := strings.Cut(strings.ToUpper(name), ".")
			return strings.ContainsRune(name, '/') || !slices.Contains([]string{"LICENSE", "LICENCE", "COPYING"}, base)
		})
	}
	for _, name := range names {
		entry := edit.logical[name]
		if entry.Kind != fileEntry {
			continue
		}
		data, edited := edit.changed[name]
		if !edited {
			var err error
			data, err = boundedPatchFile(edit.base, name, 16<<20)
			if err != nil {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: source license %q: %w", name, err)
			}
		}
		if digestBytes(data) != entry.SHA256 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source license %q changed after verification", name)
		}
		if len(bytes.TrimSpace(data)) != 0 {
			return nil
		}
	}
	if declared != "" {
		return fmt.Errorf("MANIFEST_INVALID: source license %q must be a nonempty regular file in the resulting source tree", declared)
	}
	return fmt.Errorf("MANIFEST_INVALID: the resulting source tree requires a nonempty LICENSE, LICENCE or COPYING file at its root")
}

// prepareArtifacts 逐个检查预编译归档并补齐清单中的内容摘要。保留原始回执字节，
// 需要时另建签名证明，避免修改 SDK 本身。
func (p *sparsePack) prepareArtifacts(ctx context.Context, work string, manifest []byte, draft authorPortDraft) ([]byte, []PackArtifact, []preparedSourceObject, error) {
	if p.options.ArtifactsDir == "" || len(draft.Artifacts) == 0 {
		return nil, nil, nil, fmt.Errorf("USAGE: packing a prebuilt recipe requires --artifacts-dir and at least one artifact")
	}
	var document map[string]any
	if err := toml.Unmarshal(manifest, &document); err != nil {
		return nil, nil, nil, err
	}
	var artifactFields struct {
		Artifacts []map[string]any `toml:"artifacts"`
	}
	if err := toml.Unmarshal(manifest, &artifactFields); err != nil {
		return nil, nil, nil, err
	}
	var results []PackArtifact
	var objects []preparedSourceObject
	changed := false
	version := Version{Name: draft.Port.Name, Version: draft.Port.Version, Revision: draft.Port.Revision}
	for i, artifact := range draft.Artifacts {
		before := PackArtifact{SHA256: artifact.SHA256, TreeSHA256: artifact.TreeSHA256, ReceiptSHA256: artifact.ReceiptSHA256}
		if err := model.ValidatePrebuiltArtifactDraft(&artifact); err != nil {
			return nil, nil, nil, fmt.Errorf("MANIFEST_INVALID: artifacts[%d]: %w", i, err)
		}
		variant := artifact.VariantID()
		// 已固定归档摘要时以该摘要作为文件名，首次准备没有摘要的草稿时按变体 ID 查找。
		filename := artifact.SHA256
		if filename == "" {
			filename = variant
		}
		archive := filepath.Join(p.options.ArtifactsDir, filename)
		scratch := filepath.Join(work, fmt.Sprintf("artifact-%d", i))
		if err := os.Mkdir(scratch, 0o700); err != nil {
			return nil, nil, nil, err
		}
		var proof []byte
		verify := func(data []byte) ([]byte, error) {
			subject := SignatureSubject{Kind: "receipt", Registry: p.name, Identity: version.id(p.name) + "/" + variant}
			policy := p.policy
			// 允许输入 SDK 携带尚未签名的原始回执。已有签名必须有效，未签名且本次持有私钥时另行签署。
			policy.Required = false
			payload, signed, err := VerifyEnvelope(subject, data, policy, maxReceiptSize)
			if err == nil && p.key != nil && !signed {
				proof, err = SignReceipt(p.name, version, variant, payload, p.key)
			}
			return payload, err
		}
		if err := InspectPrebuiltArchive(ctx, archive, scratch, draft.Port.Name, draft.Port.Version, draft.Port.Revision, &artifact, verify); err != nil {
			return nil, nil, nil, fmt.Errorf("artifacts[%d]: %w", i, err)
		}
		fields := artifactFields.Artifacts[i]
		if before.SHA256 != artifact.SHA256 || before.TreeSHA256 != artifact.TreeSHA256 || before.ReceiptSHA256 != artifact.ReceiptSHA256 {
			fields["sha256"], fields["tree-sha256"], fields["receipt-sha256"] = artifact.SHA256, artifact.TreeSHA256, artifact.ReceiptSHA256
			changed = true
		}
		proofDigest := ""
		if proof != nil {
			proofDigest = digestBytes(proof)
			p.receiptProofs = append(p.receiptProofs, proof)
		}
		if artifact.ReceiptProofSHA256 != "" && artifact.ReceiptProofSHA256 != proofDigest {
			return nil, nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: artifacts[%d] receipt signature proof SHA-256 does not match", i)
		}
		if proofDigest != "" && artifact.ReceiptProofSHA256 == "" {
			fields["receipt-proof-sha256"] = proofDigest
			changed = true
		}
		results = append(results, PackArtifact{Variant: variant, SHA256: artifact.SHA256, TreeSHA256: artifact.TreeSHA256,
			ReceiptSHA256: artifact.ReceiptSHA256, ReceiptProofSHA256: proofDigest})
		objects = append(objects, preparedSourceObject{path: archive, digest: artifact.SHA256})
	}
	if !changed {
		return manifest, results, objects, nil
	}
	document["artifacts"] = artifactFields.Artifacts
	data, err := toml.Marshal(document)
	return data, results, objects, err
}
