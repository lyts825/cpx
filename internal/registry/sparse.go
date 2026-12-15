package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	"cpx/internal/platform"
)

const (
	SparseKind              = "sparse"
	maxSparseConfig         = 2 << 20
	maxSparseIndex          = 8 << 20
	maxSparseVersionHistory = 32 << 20
)

// FetchPolicy controls metadata refresh and exact-digest retrieval separately.
type FetchPolicy struct {
	Refresh bool
	Fetch   bool
}

// OpenWithConfig opens a store with optional HTTPS registries. A zero policy
// keeps the store offline, including when online registries are configured.
func OpenWithConfig(ctx context.Context, cacheDir, registryDir string, config Config, policy FetchPolicy, progress func(FetchProgress)) (*Store, error) {
	store, err := Open(cacheDir, config.RegistryDir(registryDir))
	if err != nil {
		return nil, err
	}
	if config.offline {
		policy = FetchPolicy{}
	}
	store.ctx, store.config, store.policy = ctx, config, policy
	store.enableBundledRegistry()
	if len(config.Registries) > 0 && (policy.Fetch || policy.Refresh) {
		options := config.TransportOptions()
		options.Progress = progress
		transport, err := NewTransport(options)
		if err != nil {
			return nil, err
		}
		store.transport = transport
	}
	return store, nil
}

// OnlineEnabled reports whether the store is permitted to make requests.
func (s *Store) OnlineEnabled() bool {
	return s.transport != nil
}

// FetchAllowed reports the effective policy for downloading inputs outside
// the registry, including when dependencies come from an embedded mirror.
func (s *Store) FetchAllowed() bool { return s.policy.Fetch }

type sparseConfigDocument struct {
	Format             int               `json:"format"`
	Name               string            `json:"name"`
	Packages           []string          `json:"packages,omitempty"`
	TrustedKeys        map[string]string `json:"trusted-keys,omitempty"`
	RequireSignature   bool              `json:"require-signature,omitempty"`
	SignatureThreshold int               `json:"signature-threshold,omitempty"`

	signed     bool
	signatures SignaturePolicy
}

type sparseIndexDocument struct {
	Format    int                       `json:"format"`
	Name      string                    `json:"name"`
	Versions  []Version                 `json:"versions"`
	Summaries map[string]CatalogSummary `json:"summaries,omitempty"`
}

type sparseMetadataCache struct {
	Resource string    `json:"resource"`
	ETag     string    `json:"etag,omitempty"`
	SHA256   string    `json:"sha256"`
	Body     []byte    `json:"body"`
	Versions []Version `json:"versions,omitempty"`
}

// LockedSparseSnapshot reconstructs candidates from the exact records in an
// authenticated lock. It never requests current registry metadata.
func (s *Store) LockedSparseSnapshot(name, expected string, locked []Version) (*Snapshot, error) {
	return s.LockedSparseSnapshotWithProofs(LockRegistryReference{Name: name, SHA256: expected, Kind: SparseKind}, locked)
}

// LockedSparseSnapshotWithProofs authenticates only the exact metadata pinned
// in the lock. A missing proof never causes a request for a mutable endpoint.
func (s *Store) LockedSparseSnapshotWithProofs(pin LockRegistryReference, locked []Version) (*Snapshot, error) {
	if pin.Name == officialRegistryName && s.seed != nil {
		seed, err := s.seed()
		if err != nil {
			return nil, err
		}
		return seed.LockedSparseSnapshotWithProofs(pin, locked)
	}
	if !isRegistryName(pin.Name) || !validDigest(pin.SHA256) {
		return nil, fmt.Errorf("LOCK_INVALID: invalid sparse registry identity %q SHA-256 %q", pin.Name, pin.SHA256)
	}
	versions, err := parseIndexVersions(pin.Name, "", locked, true)
	if err != nil {
		return nil, fmt.Errorf("LOCK_INVALID: %w", err)
	}
	snapshot := &Snapshot{Name: pin.Name, SHA256: pin.SHA256, Kind: SparseKind, Signed: pin.Signed, store: s, versions: versions}
	if !pin.Signed {
		if s.config.TrustFor(pin.Name).Required {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s requires signatures; the lock has no signature proofs", pin.Name)
		}
		for _, record := range locked {
			if record.IndexProofSHA256 != "" || record.PortProofSHA256 != "" {
				return nil, fmt.Errorf("LOCK_INVALID: signature proofs require a signed registry")
			}
		}
		return snapshot, nil
	}
	config := new(sparseConfigDocument)
	_, err = s.signatureProof(pin.Name, pin.SHA256, signedSize(maxSparseConfig), func(body []byte) error {
		if err := s.parseAuthenticatedSparseConfig(body, pin.Name, config); err != nil {
			return err
		}
		if !config.signed {
			return fmt.Errorf("required registry configuration signature is missing")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	snapshot.signatures = config.signatures
	for _, name := range slices.Sorted(maps.Keys(versions)) {
		if err := snapshot.verifyLockedIndex(name, versions[name]); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

func (s *Store) sparseSnapshot(name string) (*Snapshot, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if snapshot := s.sparseSnapshots[name]; snapshot != nil {
		return snapshot, nil
	}
	config, body, err := s.readLocalSparseConfig()
	if err != nil {
		return nil, err
	}
	local := config != nil && config.Name == name
	if !local {
		if s.config.Registries[name].URL == "" {
			return nil, nil
		}
		config = new(sparseConfigDocument)
		body, err = s.fetchMetadata(name, "config.json", "", signedSize(maxSparseConfig), func(body []byte) ([]Version, error) {
			return nil, s.parseAuthenticatedSparseConfig(body, name, config)
		})
		if errors.Is(err, fs.ErrNotExist) {
			return nil, s.missing("registry "+name, "sparse configuration", "")
		}
		if err != nil {
			return nil, err
		}
	}
	if config.signed {
		if err := s.rememberSignatureProof(body); err != nil {
			return nil, err
		}
	}
	snapshot := &Snapshot{Name: name, SHA256: digestBytes(body), Kind: SparseKind, Signed: config.signed,
		store: s, versions: make(map[string][]Version), sparse: config, sparseLocal: local, signatures: config.signatures}
	if s.sparseSnapshots == nil {
		s.sparseSnapshots = make(map[string]*Snapshot)
	}
	s.sparseSnapshots[name] = snapshot
	return snapshot, nil
}

func (s *Store) readLocalSparseConfig() (*sparseConfigDocument, []byte, error) {
	if s.local == "" {
		return nil, nil, nil
	}
	body, err := readMetadataFile(s.local, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	var config sparseConfigDocument
	if err == nil {
		var identity struct {
			Name    string `json:"name"`
			Payload []byte `json:"payload"`
		}
		err = json.Unmarshal(body, &identity)
		if err == nil && identity.Payload != nil {
			// Use this untrusted identity only to select a local public key.
			identity.Name = ""
			err = json.Unmarshal(identity.Payload, &identity)
		}
		if err == nil && isRegistryName(identity.Name) {
			err = s.parseAuthenticatedSparseConfig(body, identity.Name, &config)
		} else if err == nil {
			err = fmt.Errorf("invalid sparse registry identity")
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: local sparse config.json: %w", err)
	}
	return &config, body, nil
}

func (s *Store) parseAuthenticatedSparseConfig(body []byte, name string, config *sparseConfigDocument) error {
	root := s.config.TrustFor(name)
	subject := SignatureSubject{Kind: "config", Registry: name, Identity: "config.json"}
	payload, signed, err := VerifyEnvelope(subject, body, root, maxSparseConfig)
	if err != nil {
		return fmt.Errorf("%w: %v", errMetadataSignature, err)
	}
	if err := parseSparseConfig(payload, name, config); err != nil {
		return err
	}
	if !signed && (config.RequireSignature || config.TrustedKeys != nil || config.SignatureThreshold != 0) {
		return fmt.Errorf("registry signing policy lacks a signature from a trusted root")
	}
	config.signed = signed
	config.signatures = root
	if signed {
		config.signatures.Required = true
		if config.TrustedKeys != nil {
			config.signatures, err = NewSignaturePolicy(true, config.SignatureThreshold, config.TrustedKeys)
		} else if config.SignatureThreshold != 0 {
			err = fmt.Errorf("signature-threshold requires explicitly delegated trusted-keys")
		}
	}
	return err
}

func parseSparseConfig(body []byte, expected string, config *sparseConfigDocument) error {
	*config = sparseConfigDocument{}
	if err := decodeRegistryJSON(body, config); err != nil {
		return err
	}
	if config.Format != 1 || !isRegistryName(config.Name) || expected != "" && config.Name != expected {
		return fmt.Errorf("unexpected sparse registry format or name for %q", expected)
	}
	seen := make(map[string]bool, len(config.Packages))
	for _, name := range config.Packages {
		key := strings.ToLower(name)
		if !isRegistryName(name) || seen[key] {
			return fmt.Errorf("invalid or duplicate sparse package name %q", name)
		}
		seen[key] = true
	}
	return nil
}

// PackageVersions loads the package's sparse index on first use. Offline
// snapshots and sparse snapshots reconstructed from locks are already loaded.
func (s *Snapshot) PackageVersions(name string) ([]Version, error) {
	if !isRegistryName(name) {
		return nil, fmt.Errorf("invalid registry package name %q", name)
	}
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	if versions, found := s.versions[name]; found || s.sparse == nil {
		return slices.Clone(versions), nil
	}
	var versions []Version
	var summaries map[string]CatalogSummary
	parse := func(body []byte) ([]Version, error) {
		var err error
		versions, err = s.authenticatedIndex(name, body, &summaries)
		return versions, err
	}
	indexPath := sparseIndexPath(name)
	var body []byte
	err := fs.ErrNotExist
	if s.sparseLocal {
		body, err = readMetadataFile(s.store.local, indexPath, signedSize(maxSparseIndex))
		if err == nil {
			_, err = parse(body)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: local sparse index %s/%s: %w", s.Name, name, err)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		body, err = s.store.fetchMetadata(s.Name, indexPath, name, signedSize(maxSparseIndex), parse)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		versions = nil
	} else if s.Signed {
		if err := s.store.rememberSignatureProof(body); err != nil {
			return nil, err
		}
	}
	s.versions[name] = versions
	if err == nil && len(summaries) != 0 {
		if s.summaries == nil {
			s.summaries = make(map[string]map[string]CatalogSummary)
		}
		s.summaries[name] = summaries
	}
	return slices.Clone(versions), nil
}

func (s *Snapshot) authenticatedIndex(name string, body []byte, summaries *map[string]CatalogSummary) ([]Version, error) {
	subject := SignatureSubject{Kind: "index", Registry: s.Name, Identity: name}
	payload, signed, err := VerifyEnvelope(subject, body, s.signatures, maxSparseIndex)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errMetadataSignature, err)
	}
	if signed != s.Signed {
		return nil, fmt.Errorf("%w: a signed index requires an authenticated registry configuration", errMetadataSignature)
	}
	var index sparseIndexDocument
	if err := decodeRegistryJSON(payload, &index); err != nil {
		return nil, err
	}
	if index.Format != 1 || index.Name != name || index.Versions == nil {
		return nil, fmt.Errorf("unexpected sparse index format or package name for %q", name)
	}
	parsed, err := parseIndexVersions(s.Name, name, index.Versions, true)
	if err != nil {
		return nil, err
	}
	versions := parsed[name]
	if err := validateCatalogSummaries(versions, index.Summaries); err != nil {
		return nil, err
	}
	if summaries != nil {
		*summaries = index.Summaries
	}
	for i := range versions {
		if signed {
			if !validDigest(versions[i].PortProofSHA256) {
				return nil, fmt.Errorf("signed index lacks a valid recipe signature proof")
			}
			versions[i].IndexProofSHA256 = digestBytes(body)
		} else if versions[i].PortProofSHA256 != "" {
			return nil, fmt.Errorf("unsigned index contains a recipe signature proof")
		}
	}
	return versions, nil
}

func (s *Snapshot) verifyLockedIndex(name string, versions []Version) error {
	digest := versions[0].IndexProofSHA256
	if !validDigest(digest) {
		return fmt.Errorf("LOCK_INVALID: missing index signature proof for %s/%s", s.Name, name)
	}
	_, err := s.store.signatureProof(s.Name, digest, signedSize(maxSparseIndex), func(body []byte) error {
		authenticated, err := s.authenticatedIndex(name, body, nil)
		if err != nil {
			return err
		}
		records := make(map[string]Version, len(authenticated))
		for _, record := range authenticated {
			records[record.id(s.Name)] = record
		}
		for i, record := range versions {
			record.Yanked = false
			expected := records[record.id(s.Name)]
			yanked := expected.Yanked
			expected.Yanked = false
			if expected != record {
				return fmt.Errorf("signed index does not authenticate lock record %s", record.id(s.Name))
			}
			versions[i].Yanked = yanked
		}
		return nil
	})
	return err
}

func parseIndexVersions(registry, pkg string, records []Version, sparse bool) (map[string][]Version, error) {
	versions := make(map[string][]Version)
	seen := make(map[string]bool)
	for _, version := range records {
		id := version.id(registry)
		_, versionErr := semver.StrictNewVersion(version.Version)
		validSource := validDigest(version.SourceTreeSHA256) &&
			(version.SourceKind == "" && validDigest(version.ArchiveSHA256) || version.SourceKind == "files" && version.ArchiveSHA256 == "") ||
			version.SourceKind == PrebuiltSourceKind && version.ArchiveSHA256 == "" && version.SourceTreeSHA256 == ""
		validPort := validDigest(version.PortTreeSHA256) &&
			(validDigest(version.PortArchiveSHA256) || !sparse && version.PortArchiveSHA256 == "")
		if !isRegistryName(version.Name) || pkg != "" && version.Name != pkg || versionErr != nil || version.Revision <= 0 ||
			!validSource || !validPort ||
			version.PortProofSHA256 != "" && !validDigest(version.PortProofSHA256) ||
			version.IndexProofSHA256 != "" && !validDigest(version.IndexProofSHA256) {
			return nil, fmt.Errorf("invalid version record %s", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate version record %s", id)
		}
		seen[id] = true
		versions[version.Name] = append(versions[version.Name], version)
	}
	return versions, nil
}

func sparseIndexPath(name string) string {
	return "index/" + strings.ToLower(name[:min(2, len(name))]) + "/" + name + ".json"
}

func sparseArchivePath(digest string) string {
	return "archives/sha256/" + digest[:2] + "/" + digest
}

func sparsePortPath(treeDigest string) string {
	return "ports/sha256/" + treeDigest[:2] + "/" + treeDigest + ".tar.zst"
}

func decodeRegistryJSON(body []byte, document any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(document); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected data after registry JSON document")
	}
	return nil
}

func readMetadataFile(root, path string, limit int64) ([]byte, error) {
	file, err := openRegular(root, path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = fmt.Errorf("registry metadata exceeds %d bytes", limit)
	}
	return body, err
}

func (s *Store) endpoint(registry, path string) (string, error) {
	endpoint, err := s.canonicalEndpoint(registry, path)
	if err != nil || endpoint == "" {
		return endpoint, err
	}
	return s.config.RewriteURL(endpoint), nil
}

func (s *Store) canonicalEndpoint(registry, path string) (string, error) {
	root := s.config.Registries[registry].URL
	if root == "" {
		return "", nil
	}
	endpoint, err := url.JoinPath(root, path)
	if err != nil {
		return "", fmt.Errorf("invalid endpoint for registry %s", registry)
	}
	return endpoint, nil
}

func (s *Store) fetchMetadata(registry, path, pkg string, limit int64, verify func([]byte) ([]Version, error)) ([]byte, error) {
	canonical, err := s.canonicalEndpoint(registry, path)
	if err != nil {
		return nil, err
	}
	if canonical == "" {
		return nil, fs.ErrNotExist
	}
	endpoint := s.config.RewriteURL(canonical)
	resource := digestBytes([]byte(endpoint))
	label := "registry " + registry + " " + path
	root, name := filepath.Join(s.cache, "metadata"), digestBytes([]byte(canonical))+".json"
	cacheLimit := 2*limit + 4096
	if pkg != "" {
		cacheLimit += maxSparseVersionHistory
	}
	refresh := s.policy.Refresh && s.transport != nil
	if refresh {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, err
		}
		unlock, err := platform.LeaseFile(s.ctx, filepath.Join(root, name+".lock"), platform.ExclusiveLease)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var cache sparseMetadataCache
	old, err := readMetadataFile(root, name, cacheLimit)
	if err == nil {
		err = decodeRegistryJSON(old, &cache)
		if err == nil && (int64(len(cache.Body)) > limit || digestBytes(cache.Body) != cache.SHA256 ||
			!validDigest(cache.Resource) || cache.ETag != "" && !validFetchETag(cache.ETag)) {
			err = fmt.Errorf("cached metadata digest, length, or validator is invalid")
		}
		if err == nil {
			_, err = parseIndexVersions(registry, pkg, cache.Versions, true)
		}
		if err == nil {
			var versions []Version
			versions, err = verify(cache.Body)
			if err == nil {
				cache.Versions, err = rememberSparseVersions(registry, cache.Versions, versions)
			}
		}
	}
	// A changed local policy or delegated key set may invalidate an old
	// validator. Obtain a complete document and verify it under current trust.
	if refresh && errors.Is(err, errMetadataSignature) {
		cache.Resource, cache.ETag, cache.Body = "", "", nil
		err = fs.ErrNotExist
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: cached %s: %w", label, err)
	}
	if !refresh {
		return cache.Body, err
	}
	var etag string
	if cache.Resource == resource {
		etag = cache.ETag
	}
	stage, err := os.MkdirTemp(root, ".metadata-")
	if err != nil {
		return nil, err
	}
	defer platform.RemoveAll(stage)
	const bodyName = "body"
	result, err := s.transport.Fetch(s.ctx, FetchRequest{URLs: []string{endpoint}, MaxBytes: limit, IfNoneMatch: etag, Label: label}, filepath.Join(stage, bodyName))
	if errors.Is(err, ErrDownloadNotFound) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if result.NotModified {
		if etag == "" {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s returned an unrequested 304 response", label)
		}
		return cache.Body, nil
	}
	body, err := readMetadataFile(stage, bodyName, limit)
	if err == nil {
		var versions []Version
		versions, err = verify(body)
		if err == nil {
			cache.Versions, err = rememberSparseVersions(registry, cache.Versions, versions)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", label, err)
	}
	cache.Resource, cache.ETag, cache.SHA256, cache.Body = resource, result.ETag, digestBytes(body), body
	encoded, err := json.Marshal(cache)
	if err != nil {
		return nil, err
	}
	if int64(len(encoded)) > cacheLimit {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s exceeds the cached metadata limit", label)
	}
	if err := platform.WriteFile(filepath.Join(root, name), encoded, 0o600); err != nil {
		return nil, err
	}
	return body, nil
}

func rememberSparseVersions(registry string, history, current []Version) ([]Version, error) {
	known := make(map[string]Version, len(history)+len(current))
	for _, versions := range [][]Version{history, current} {
		for _, version := range versions {
			id := version.id(registry)
			version.Yanked, version.IndexProofSHA256, version.PortProofSHA256 = false, "", ""
			if prior, exists := known[id]; exists && prior != version {
				return nil, fmt.Errorf("%s changed immutable content; publish a new recipe revision", id)
			}
			known[id] = version
		}
	}
	result := make([]Version, 0, len(known))
	for _, version := range known {
		result = append(result, version)
	}
	slices.SortFunc(result, compareVersions)
	return result, nil
}
