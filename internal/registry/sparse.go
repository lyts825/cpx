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

	"kaede/internal/platform"
)

// 分开限制仓库配置、单包索引和历史记录的字节数，避免一个大型索引耗尽全部元数据预算。
const (
	SparseKind              = "sparse"
	maxSparseConfig         = 2 << 20
	maxSparseIndex          = 8 << 20
	maxSparseVersionHistory = 32 << 20
)

// FetchPolicy 将刷新可变元数据与获取已知摘要对象的权限分开，零值表示离线使用。
type FetchPolicy struct {
	Refresh bool
	Fetch   bool
}

// OpenWithConfig 结合用户配置和本次命令的策略打开仓库。离线设置优先，
// 只有配置了网络入口且策略允许请求时才初始化传输层。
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

// OnlineEnabled 报告仓库是否已启用网络传输，不代表当前策略允许任意种类的请求。
func (s *Store) OnlineEnabled() bool {
	return s.transport != nil
}

// FetchAllowed 返回下载外部输入所需的有效授权，即使依赖来自内嵌镜像也要单独判断。
func (s *Store) FetchAllowed() bool { return s.policy.Fetch }

// sparseConfigDocument 描述稀疏仓库的根元数据。signed 与 signatures 由本地验证过程填入，
// 无法直接从远端文档反序列化。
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

// sparseIndexDocument 以单个包为单位提供版本、修订记录和可选的目录摘要，便于按需加载。
type sparseIndexDocument struct {
	Format    int                       `json:"format"`
	Name      string                    `json:"name"`
	Versions  []Version                 `json:"versions"`
	Summaries map[string]CatalogSummary `json:"summaries,omitempty"`
}

// sparseMetadataCache 缓存正文、摘要、实际请求地址的标识和条件请求所用的 ETag。
// Versions 额外保存已见过的不可变版本内容。
type sparseMetadataCache struct {
	Resource string    `json:"resource"`
	ETag     string    `json:"etag,omitempty"`
	SHA256   string    `json:"sha256"`
	Body     []byte    `json:"body"`
	Versions []Version `json:"versions,omitempty"`
}

// LockedSparseSnapshot 从已验证的锁定记录还原指定版本候选，不请求仓库的当前元数据。
// 签名仓库需通过带证明的入口重放。
func (s *Store) LockedSparseSnapshot(name, expected string, locked []Version) (*Snapshot, error) {
	return s.LockedSparseSnapshotWithProofs(LockRegistryReference{Name: name, SHA256: expected, Kind: SparseKind}, locked)
}

// LockedSparseSnapshotWithProofs 仅用锁文件指定的精确元数据与证明重建快照。
// 缺失证明时不会向可变的当前索引请求替代内容。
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
	// 未签名的记录既不能绕过本地强制验签策略，也不能混入只对签名仓库有效的证明字段。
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
	// 先验证锁定的根配置，取得受信任的委派密钥，再逐包核对签名索引中的锁定版本。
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

// sparseSnapshot 为同一仓库只建立一次当前稀疏视图。优先匹配本地配置，
// 必要时依据策略读取缓存或刷新配置，单包索引留到首次查询时加载。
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

// readLocalSparseConfig 读取离线镜像根部的 config.json，缺失表示没有稀疏配置。
// 文件存在但格式或认证无效时不能回退到其他来源。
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
			// 此时签名信封中的名称还未认证，只能用来选择本地信任的公钥，随后必须验证整个签名文档。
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

// parseAuthenticatedSparseConfig 以本地根策略验证配置，再决定包索引与配方采用的密钥。
// 只有经过签名的配置可以委派密钥或声明签名阈值。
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

// parseSparseConfig 严格验证稀疏配置格式和仓库名称，对包名做大小写折叠后去重，
// 避免同名索引产生歧义。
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

// PackageVersions 首次查询某包时加载对应的稀疏索引。
// 完整索引和从锁文件重放的快照已包含候选记录，直接返回副本。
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
	// 缺失的包也登记为空结果，使同一快照内的后续查询有一致的结果且无需重复访问。
	s.versions[name] = versions
	if err == nil && len(summaries) != 0 {
		if s.summaries == nil {
			s.summaries = make(map[string]map[string]CatalogSummary)
		}
		s.summaries[name] = summaries
	}
	return slices.Clone(versions), nil
}

// authenticatedIndex 按仓库与包名验证索引签名，检查索引和根配置的签名状态一致，
// 再校验版本、目录摘要与每份配方的证明引用。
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

// verifyLockedIndex 按锁中固定的索引证明恢复经过认证的记录并逐项比对。
// 撤回状态不参与内容身份比较，最终以签名索引中的值为准。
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

// parseIndexVersions 按包名归组并拒绝重复修订。
// 归档、逐文件和纯预编译来源各有不同的摘要组合，稀疏仓库还必须固定配方归档摘要。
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

// sparseIndexPath 用包名前两个字符的小写形式分片，单字符包名直接使用该字符，
// 文件名保留原名。
func sparseIndexPath(name string) string {
	return "index/" + strings.ToLower(name[:min(2, len(name))]) + "/" + name + ".json"
}

// sparseArchivePath 由已验证的源码摘要生成对象路径，用前两个十六进制字符分散目录条目。
func sparseArchivePath(digest string) string {
	return "archives/sha256/" + digest[:2] + "/" + digest
}

// sparsePortPath 按配方树摘要定位压缩包，传输字节还需与版本记录中的归档摘要单独比对。
func sparsePortPath(treeDigest string) string {
	return "ports/sha256/" + treeDigest[:2] + "/" + treeDigest + ".tar.zst"
}

// decodeRegistryJSON 只接受一个完整 JSON 文档，拒绝未知字段及尾随值，
// 避免静默忽略不支持的元数据。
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

// readMetadataFile 从仓库根内读取常规元数据文件，以多读一个字节的方式识别超出上限的输入。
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

// endpoint 构造仓库对象地址，再按用户镜像规则改写。没有配置网络入口时保留空地址。
func (s *Store) endpoint(registry, path string) (string, error) {
	endpoint, err := s.canonicalEndpoint(registry, path)
	if err != nil || endpoint == "" {
		return endpoint, err
	}
	return s.config.RewriteURL(endpoint), nil
}

// canonicalEndpoint 在仓库配置的原始基址上拼接对象路径，供镜像改写前确定稳定的缓存身份。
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

// fetchMetadata 读取并按当前策略验证稀疏元数据。允许刷新时在对象锁内进行条件请求，
// 只有新正文和历史版本约束都通过校验后才原子更新缓存。
func (s *Store) fetchMetadata(registry, path, pkg string, limit int64, verify func([]byte) ([]Version, error)) ([]byte, error) {
	canonical, err := s.canonicalEndpoint(registry, path)
	if err != nil {
		return nil, err
	}
	if canonical == "" {
		return nil, fs.ErrNotExist
	}
	endpoint := s.config.RewriteURL(canonical)
	// 缓存文件名绑定规范地址，ETag 则绑定实际镜像地址。切换镜像时可以复核旧正文，
	// 但不能把旧站点的验证器发往新站点。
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
	// 本地策略或委派密钥变化可能使旧签名失效。允许刷新时丢弃旧验证器并取得完整文档，
	// 按当前信任策略重新验证。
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
	// 只有确实发送过匹配的 ETag 才能接受 304，此时返回的是前面已重新验证的缓存正文。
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

// rememberSparseVersions 合并历次见过的版本身份，忽略可变的撤回状态和可轮换的签名证明。
// 相同包、版本与修订号若指向不同内容，必须另发新修订。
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
