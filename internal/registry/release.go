package registry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/version"
)

// maxSums 限制发行校验清单的原文大小，签名信封按编码后的额外开销另行计算上限。
const maxSums = 16 << 10

// releaseAsset 只允许发行流程约定的文件名，
// 避免清单中的任意路径被当作待签名或待验证的资产。
var releaseAsset = regexp.MustCompile(`^(?:kaede(?:-vm|-light)?-(?:windows-amd64\.exe|linux-amd64)|cpx-toolchain-(?:windows|linux)-amd64(?:-cross)?\.tar\.zst|kaede-windows-amd64\.zip|kaede-linux-amd64\.tar\.gz|kaede-(?:offline-)?registry\.zip|wasi-sdk-[0-9]+\.[0-9]+-x86_64-(?:windows|linux)\.tar\.gz)$`)

// releaseSubject 将校验清单绑定到验证程序自身的发行版本。
// 其他发行版的签名或普通仓库签名即使有效也不能混用。
func releaseSubject() SignatureSubject {
	return SignatureSubject{Kind: "release", Registry: "cpx", Identity: version.String() + "/SHA256SUMS"}
}

// SignRelease 逐个核实清单中的发行文件后，独占创建分离签名文件并返回公钥指纹。
// 签名环境须保证暂存目录在检查期间不被其他写入方修改。
func SignRelease(dir, key string) (string, error) {
	if dir == "" || key == "" {
		return "", fmt.Errorf("expected a release directory and signing key")
	}
	publisher := sparsePack{options: PackOptions{SignKey: key}}
	if err := publisher.loadSigningKey(dir, nil); err != nil {
		return "", err
	}
	defer clear(publisher.key)
	sums, err := readMetadataFile(dir, "SHA256SUMS", maxSums)
	if err != nil {
		return "", err
	}
	if err := checkReleaseFiles(dir, sums, ""); err != nil {
		return "", err
	}
	proof, err := SignEnvelope(releaseSubject(), sums, publisher.key)
	if err != nil {
		return "", err
	}
	if _, err := platform.CreateFile(filepath.Join(dir, "SHA256SUMS.sig"), proof, 0644); err != nil {
		return "", err
	}
	return publisher.keyID, nil
}

// VerifyRelease 使用独立取得的公钥验证发行清单，并核对签名负载与本地清单原文。
// only 非空时只对选定文件计算内容摘要，仍检查完整清单结构。
func VerifyRelease(dir, encoded, only string) (string, error) {
	if dir == "" || len(encoded) != base64.StdEncoding.EncodedLen(ed25519.PublicKeySize) {
		return "", fmt.Errorf("expected a release directory and base64 Ed25519 public key")
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return "", fmt.Errorf("invalid Ed25519 public key")
	}
	id := VerificationKeyID(key)
	policy, err := NewSignaturePolicy(true, 1, map[string]string{id: encoded})
	if err != nil {
		return "", err
	}
	data, err := readMetadataFile(dir, "SHA256SUMS.sig", signedSize(maxSums))
	if err != nil {
		return "", err
	}
	payload, signed, err := VerifyEnvelope(releaseSubject(), data, policy, maxSums)
	if err != nil || !signed {
		return "", fmt.Errorf("release signature invalid for Kaede %s and key %s", version.String(), id)
	}
	sums, err := readMetadataFile(dir, "SHA256SUMS", maxSums)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(payload, sums) {
		return "", fmt.Errorf("SHA256SUMS differs from its signed payload")
	}
	if err := checkReleaseFiles(dir, sums, only); err != nil {
		return "", err
	}
	return id, nil
}

// checkReleaseFiles 验证每行的摘要、文件名和唯一性，再核对选定文件的实际内容。
// 清单还必须包含成套的平台程序与工具链归档。
func checkReleaseFiles(dir string, sums []byte, only string) error {
	if len(sums) == 0 || sums[len(sums)-1] != '\n' {
		return fmt.Errorf("invalid SHA256SUMS")
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(sums[:len(sums)-1]), "\n") {
		digest, name, found := strings.Cut(line, "  ")
		if !found || !validDigest(digest) || !releaseAsset.MatchString(name) || seen[name] {
			return fmt.Errorf("invalid or duplicate SHA256SUMS entry %q", name)
		}
		seen[name] = true
		if only != "" && only != name {
			continue
		}
		file, err := openRegular(dir, name)
		if err != nil {
			return err
		}
		actual, err := hashFile(file)
		file.Close()
		if err != nil {
			return err
		}
		if actual != digest {
			return fmt.Errorf("SHA256SUMS mismatch for %s", name)
		}
	}
	if only != "" && !seen[only] {
		return fmt.Errorf("asset %q is not signed", only)
	}
	if !seen["kaede-linux-amd64"] && !seen["kaede-windows-amd64.exe"] {
		return fmt.Errorf("SHA256SUMS has no kaede executable")
	}
	// 每个平台的主程序与虚拟机必须配对，精简程序必须有独立工具链，
	// 交叉编译归档也须对应一个主程序。
	for _, host := range []string{"linux-amd64", "windows-amd64.exe"} {
		if seen["kaede-"+host] != seen["kaede-vm-"+host] {
			return fmt.Errorf("missing kaede or kaede-vm counterpart for %s", host)
		}
		base := "cpx-toolchain-" + strings.TrimSuffix(host, ".exe")
		if seen["kaede-light-"+host] != seen[base+".tar.zst"] ||
			!seen["kaede-"+host] && (seen["kaede-light-"+host] || seen[base+"-cross.tar.zst"]) {
			return fmt.Errorf("incomplete toolchain release for %s", host)
		}
	}
	return nil
}
