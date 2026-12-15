package registry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"cpx/internal/platform"
	"cpx/internal/version"
)

const maxSums = 16 << 10

var releaseAsset = regexp.MustCompile(`^(?:cpx(?:-vm|-light)?-(?:windows-amd64\.exe|linux-amd64)|cpx-toolchain-(?:windows|linux)-amd64(?:-cross)?\.tar\.zst|cpx-(?:offline-)?registry\.zip|wasi-sdk-[0-9]+\.[0-9]+-x86_64-(?:windows|linux)\.tar\.gz)$`)

// Bind the checksums to the verifier's own release version. A valid
// registry signature or a signature from another release is insufficient.
func releaseSubject() SignatureSubject {
	return SignatureSubject{Kind: "release", Registry: "cpx", Identity: version.String() + "/SHA256SUMS"}
}

// SignRelease checks each named asset before publishing a detached proof.
// The signing machine must have exclusive control of the staging directory.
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

// VerifyRelease requires an independently obtained public key. A nonempty
// only checks a single downloaded file in addition to the signed manifest.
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
		return "", fmt.Errorf("release signature invalid for cpx %s and key %s", version.String(), id)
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
	if !seen["cpx-linux-amd64"] && !seen["cpx-windows-amd64.exe"] {
		return fmt.Errorf("SHA256SUMS has no cpx executable")
	}
	for _, host := range []string{"linux-amd64", "windows-amd64.exe"} {
		if seen["cpx-"+host] != seen["cpx-vm-"+host] {
			return fmt.Errorf("missing cpx or cpx-vm counterpart for %s", host)
		}
		base := "cpx-toolchain-" + strings.TrimSuffix(host, ".exe")
		if seen["cpx-light-"+host] != seen[base+".tar.zst"] ||
			!seen["cpx-"+host] && (seen["cpx-light-"+host] || seen[base+"-cross.tar.zst"]) {
			return fmt.Errorf("incomplete toolchain release for %s", host)
		}
	}
	return nil
}
