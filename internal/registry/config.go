package registry

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
)

// Config 汇集工程路由、用户设置和发行版内置的信任配置。这里只保存凭据对应的环境变量名，
// 实际值在请求时才读取。
type Config struct {
	defaultRegistry string
	builtInRegistry string
	offline         bool
	Registries      map[string]model.Registry

	localDir    string
	mirrors     []mirrorRule
	transport   TransportOptions
	credentials map[string]string
	trust       map[string]SignaturePolicy
}

// mirrorRule 将已规范化的来源前缀映射到镜像前缀，匹配时分别检查协议、主机和路径边界。
type mirrorRule struct {
	from *url.URL
	to   *url.URL
}

// userRegistry 在公开仓库路由之外保存用户指定的凭据与信任设置。
// 指针字段用来区分未设置与显式覆盖默认值。
type userRegistry struct {
	model.Registry
	TokenEnv           *string           `toml:"token-env"`
	TrustedKeys        map[string]string `toml:"trusted-keys"`
	RequireSignature   *bool             `toml:"require-signature"`
	SignatureThreshold *int              `toml:"signature-threshold"`
}

// userTransport 表示一层用户传输选项。未出现的字段保留下层配置，
// 零次重试等显式设置仍然有效。
type userTransport struct {
	Timeout       *string `toml:"timeout"`
	MaxConcurrent *int    `toml:"max-concurrent"`
	Retries       *int    `toml:"retries"`
	CABundle      *string `toml:"ca-bundle"`
	Proxy         *string `toml:"proxy"`
	AllowInsecure *bool   `toml:"allow-insecure"`
}

// userRegistryFile 对应 registries.toml 顶层结构，
// 凭据和信任策略只从受支持的用户配置层读取。
type userRegistryFile struct {
	DefaultRegistry *string                 `toml:"default-registry"`
	Offline         *bool                   `toml:"offline"`
	Registries      map[string]userRegistry `toml:"registries"`
	Mirrors         map[string]string       `toml:"mirrors"`
	Transport       userTransport           `toml:"transport"`
}

// credentialBinding 将凭据环境变量名绑定到声明时的 HTTPS 源，
// 避免后续路由变更把该凭据发往另一个站点。
type credentialBinding struct {
	origin string
	env    string
}

// officialRegistryName 是发行版内嵌镜像和官方在线入口共用的仓库名称。
const officialRegistryName = "cpx"

// officialRegistryURL 与 officialRegistryKey 由发布流程成对注入，
// 分别提供官方 HTTPS 基址和经 Base64 编码的 Ed25519 原始公钥。
var officialRegistryURL, officialRegistryKey string

// LoadConfig 依次合并默认用户文件、根清单及环境变量指定的覆盖项。这个阶段只读取本地配置，
// 不访问网络。
func LoadConfig(project *model.Manifest) (Config, error) {
	userPath := ""
	if dir, err := os.UserConfigDir(); err == nil {
		userPath = filepath.Join(dir, "kaede", "registries.toml")
	}
	return loadRegistryConfig(project, userPath, os.Getenv("KAEDE_REGISTRY_CONFIG"), os.Getenv("KAEDE_MIRROR"), os.Getenv("KAEDE_REGISTRY_DIR"))
}

// loadRegistryConfig 以发行版默认值为起点叠加各层设置。
// 等最终路由确定后再生成签名策略、筛选凭据绑定并排序镜像规则。
func loadRegistryConfig(project *model.Manifest, userPath, overridePath, mirror, localDir string) (Config, error) {
	config := Config{
		Registries:  make(map[string]model.Registry),
		localDir:    localDir,
		transport:   TransportOptions{Timeout: defaultFetchTimeout, MaxConcurrent: defaultFetchConcurrency, Retries: 2},
		credentials: make(map[string]string),
	}
	mirrors := make(map[string]mirrorRule)
	bindings := make(map[string]credentialBinding)
	trust := make(map[string]userRegistry)
	if err := config.setBuiltInRegistry(officialRegistryURL, officialRegistryKey, trust); err != nil {
		return Config{}, err
	}
	if err := config.loadUserFile(userPath, true, mirrors, bindings, trust); err != nil {
		return Config{}, err
	}
	if project != nil {
		if err := mergeRegistryRoutes(config.Registries, mirrors, project.Registries, project.Mirrors); err != nil {
			return Config{}, err
		}
	}
	if err := config.loadUserFile(overridePath, false, mirrors, bindings, trust); err != nil {
		return Config{}, err
	}
	if mirror != "" {
		from, to, ok := strings.Cut(mirror, "=")
		if !ok {
			return Config{}, fmt.Errorf("KAEDE_MIRROR must specify a FROM=TO URL prefix mapping")
		}
		if err := mergeRegistryRoutes(config.Registries, mirrors, nil, map[string]string{from: to}); err != nil {
			return Config{}, fmt.Errorf("KAEDE_MIRROR: %w", err)
		}
	}
	if err := model.ValidateRegistryRoutes(config.Registries, nil); err != nil {
		return Config{}, err
	}
	config.trust = make(map[string]SignaturePolicy, len(trust))
	for _, name := range slices.Sorted(maps.Keys(trust)) {
		entry := trust[name]
		required := entry.RequireSignature != nil && *entry.RequireSignature
		threshold := 0
		if entry.SignatureThreshold != nil {
			threshold = *entry.SignatureThreshold
			if threshold < 1 {
				return Config{}, fmt.Errorf("registries.%s.signature-threshold: expected a positive integer", name)
			}
		}
		policy, err := NewSignaturePolicy(required, threshold, entry.TrustedKeys)
		if err != nil {
			return Config{}, fmt.Errorf("registries.%s: %w", name, err)
		}
		config.trust[name] = policy
	}
	// 只保留与最终源一致的凭据绑定。同一个 HTTPS 源不能同时指定两个不同的凭据环境变量。
	for _, name := range slices.Sorted(maps.Keys(bindings)) {
		binding := bindings[name]
		origin, err := TransportOrigin(config.Registries[name].URL)
		if err != nil || binding.origin != origin {
			continue
		}
		if prior := config.credentials[origin]; prior != "" && prior != binding.env {
			return Config{}, fmt.Errorf("registries.%s.token-env: conflicting credentials for the same HTTPS origin", name)
		}
		config.credentials[origin] = binding.env
	}
	// 优先匹配更长的路径前缀，长度相同时按来源 URL 排序，避免依赖映射的遍历顺序。
	config.mirrors = slices.Collect(maps.Values(mirrors))
	slices.SortFunc(config.mirrors, func(a, b mirrorRule) int {
		if length := len(b.from.Path) - len(a.from.Path); length != 0 {
			return length
		}
		return strings.Compare(a.from.String(), b.from.String())
	})
	return config, nil
}

// setBuiltInRegistry 允许发行版不提供内置仓库。
// 启用时要求 HTTPS 入口与规范编码的公钥同时有效，并为该仓库默认开启强制验签。
func (c *Config) setBuiltInRegistry(endpoint, encoded string, trust map[string]userRegistry) error {
	if endpoint == "" && encoded == "" {
		return nil
	}
	route, err := model.RegistryURL(endpoint)
	if err != nil || route.Scheme != "https" {
		return fmt.Errorf("built-in registry requires an HTTPS base URL")
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize || encoded != base64.StdEncoding.EncodeToString(key) {
		return fmt.Errorf("built-in registry requires a base64 Ed25519 public key")
	}
	c.builtInRegistry = officialRegistryName
	c.Registries[officialRegistryName] = model.Registry{Kind: SparseKind, URL: route.String()}
	required := true
	trust[officialRegistryName] = userRegistry{
		RequireSignature: &required,
		TrustedKeys:      map[string]string{VerificationKeyID(key): encoded},
	}
	return nil
}

// RegistryDir 优先采用本次调用显式提供的离线目录，未指定时沿用配置中的本地输入。
func (c Config) RegistryDir(override string) string {
	if override != "" {
		return override
	}
	return c.localDir
}

// TrustFor 按不区分大小写的仓库名查询独立于远端元数据的根信任策略。
func (c Config) TrustFor(name string) SignaturePolicy {
	return c.trust[strings.ToLower(name)]
}

// RewriteURL 以来源和完整路径边界为条件替换最长的镜像前缀。
// 带查询参数的 URL 只能在同源内改写，避免把参数泄露给另一站点。
func (c Config) RewriteURL(raw string) string {
	if len(c.mirrors) == 0 {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || model.ValidateSourceURL(raw) != nil {
		return raw
	}
	base := *parsed
	base.RawQuery, base.ForceQuery = "", false
	source, err := model.RegistryURL(base.String())
	if err != nil {
		return raw
	}
	for _, rule := range c.mirrors {
		if source.Scheme != rule.from.Scheme || source.Host != rule.from.Host {
			continue
		}
		if source.Path != rule.from.Path && !strings.HasPrefix(source.Path, rule.from.Path+"/") {
			continue
		}
		if (parsed.RawQuery != "" || parsed.ForceQuery) && (source.Scheme != rule.to.Scheme || source.Host != rule.to.Host) {
			return raw
		}
		rewrite := *rule.to
		rewrite.Path += strings.TrimPrefix(source.Path, rule.from.Path)
		if strings.HasSuffix(parsed.Path, "/") {
			rewrite.Path += "/"
		}
		rewrite.RawQuery, rewrite.ForceQuery = parsed.RawQuery, parsed.ForceQuery
		return rewrite.String()
	}
	return raw
}

// TransportOptions 返回本次传输配置的副本。只有匹配已绑定的来源时才读取环境变量，
// 凭据为空或含不可用字符时不生成请求头。
func (c Config) TransportOptions() TransportOptions {
	options := c.transport
	if len(c.credentials) != 0 {
		options.Authorization = func(origin string) (string, error) {
			env := c.credentials[origin]
			if env == "" {
				return "", nil
			}
			token := os.Getenv(env)
			if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) {
				return "", fmt.Errorf("invalid or missing registry credential in %s", env)
			}
			return "Bearer " + token, nil
		}
	}
	return options
}

// mergeRegistryRoutes 先整体验证本层仓库与镜像路由，
// 再按规范化基址覆盖同名配置或相同来源前缀。
func mergeRegistryRoutes(result map[string]model.Registry, rules map[string]mirrorRule, registries map[string]model.Registry, mirrors map[string]string) error {
	if err := model.ValidateRegistryRoutes(registries, mirrors); err != nil {
		return err
	}
	for name, entry := range registries {
		base, _ := model.RegistryURL(entry.URL)
		entry.Kind, entry.URL = "sparse", base.String()
		result[name] = entry
	}
	for from, to := range mirrors {
		source, _ := model.RegistryURL(from)
		destination, _ := model.RegistryURL(to)
		rules[source.String()] = mirrorRule{from: source, to: destination}
	}
	return nil
}

// credentialVariable 限制 token-env 只能填写环境变量名，禁止把令牌值或表达式当作配置引用。
var credentialVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// loadUserFile 读取指定层的配置，默认用户文件缺失时可以跳过，
// 显式指定的覆盖文件无法打开则报错。
func (c *Config) loadUserFile(name string, optional bool, mirrors map[string]mirrorRule, bindings map[string]credentialBinding, trust map[string]userRegistry) error {
	if name == "" {
		return nil
	}
	file, err := os.Open(name)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("registry configuration: %w", err)
	}
	defer file.Close()
	if err := c.readUserFile(file, mirrors, bindings, trust); err != nil {
		return fmt.Errorf("registry configuration %s: %w", name, err)
	}
	return nil
}

// readUserFile 严格解析用户 TOML 并按字段合并。诊断只报告错误类型或位置，
// 避免把配置内容带入错误消息。
func (c *Config) readUserFile(file *os.File, mirrors map[string]mirrorRule, bindings map[string]credentialBinding, trust map[string]userRegistry) error {
	var doc userRegistryFile
	if err := toml.NewDecoder(file).DisallowUnknownFields().Decode(&doc); err != nil {
		var unknown *toml.StrictMissingError
		var invalid *toml.DecodeError
		switch {
		case errors.As(err, &unknown):
			return fmt.Errorf("unsupported TOML field in registries.toml")
		case errors.As(err, &invalid):
			line, column := invalid.Position()
			return fmt.Errorf("invalid TOML at line %d, column %d", line, column)
		default:
			return fmt.Errorf("could not read registries.toml")
		}
	}
	if err := doc.Transport.apply(&c.transport, filepath.Dir(file.Name())); err != nil {
		return err
	}
	if doc.DefaultRegistry != nil {
		if *doc.DefaultRegistry != "" && !isRegistryName(*doc.DefaultRegistry) {
			return fmt.Errorf("default-registry: expected a registry name")
		}
		c.defaultRegistry = *doc.DefaultRegistry
	}
	if doc.Offline != nil {
		c.offline = *doc.Offline
	}
	registries := make(map[string]model.Registry, len(doc.Registries))
	names := make(map[string]bool, len(doc.Registries))
	for _, name := range slices.Sorted(maps.Keys(doc.Registries)) {
		entry := doc.Registries[name]
		key := strings.ToLower(name)
		if !isRegistryName(name) || names[key] {
			return fmt.Errorf("invalid or duplicate registry name")
		}
		names[key] = true
		// 信任配置与路由分层处理，允许只更新某仓库的公钥、阈值或签名要求而不重写其地址。
		if entry.TrustedKeys != nil || entry.RequireSignature != nil || entry.SignatureThreshold != nil {
			layer := trust[key]
			if entry.TrustedKeys != nil {
				layer.TrustedKeys = entry.TrustedKeys
			}
			if entry.RequireSignature != nil {
				layer.RequireSignature = entry.RequireSignature
			}
			if entry.SignatureThreshold != nil {
				layer.SignatureThreshold = entry.SignatureThreshold
			}
			trust[key] = layer
			if entry.URL == "" && entry.Kind == "" && entry.TokenEnv == nil {
				continue
			}
		}
		registries[name] = entry.Registry
	}
	if err := mergeRegistryRoutes(c.Registries, mirrors, registries, doc.Mirrors); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(doc.Registries)) {
		entry := doc.Registries[name]
		if entry.TokenEnv == nil {
			continue
		}
		// 显式空串用于撤销前一层的凭据绑定，省略字段则保留原设置。
		if *entry.TokenEnv == "" {
			delete(bindings, name)
			continue
		}
		origin, err := TransportOrigin(c.Registries[name].URL)
		if err != nil || !strings.HasPrefix(origin, "https://") || !credentialVariable.MatchString(*entry.TokenEnv) {
			return fmt.Errorf("registries.%s.token-env: expected an environment variable name for an HTTPS endpoint", name)
		}
		bindings[name] = credentialBinding{origin: origin, env: *entry.TokenEnv}
	}
	return nil
}

// apply 检查超时、并发度和重试次数并应用本层选项。
// 相对 CA 文件路径以声明它的配置文件为基准，代理必须是无凭据的源地址或 direct。
func (t userTransport) apply(options *TransportOptions, dir string) error {
	if t.Timeout != nil {
		value, err := time.ParseDuration(*t.Timeout)
		if err != nil || value <= 0 {
			return fmt.Errorf("transport.timeout: expected a positive duration")
		}
		options.Timeout = value
	}
	if t.MaxConcurrent != nil {
		if *t.MaxConcurrent < 1 || *t.MaxConcurrent > 128 {
			return fmt.Errorf("transport.max-concurrent: expected an integer from 1 to 128")
		}
		options.MaxConcurrent = *t.MaxConcurrent
	}
	if t.Retries != nil {
		if *t.Retries < 0 || *t.Retries > 10 {
			return fmt.Errorf("transport.retries: expected an integer from 0 to 10")
		}
		options.Retries = *t.Retries
	}
	if t.CABundle != nil {
		options.CABundle = *t.CABundle
		if options.CABundle != "" && !filepath.IsAbs(options.CABundle) {
			options.CABundle = filepath.Join(dir, options.CABundle)
		}
	}
	if t.Proxy != nil {
		if *t.Proxy != "" && *t.Proxy != "direct" {
			base, err := model.RegistryURL(*t.Proxy)
			if err != nil || base.Path != "" {
				return fmt.Errorf("transport.proxy: expected an HTTP or HTTPS origin without credentials, or direct")
			}
		}
		options.Proxy = *t.Proxy
	}
	if t.AllowInsecure != nil {
		options.AllowInsecure = *t.AllowInsecure
	}
	return nil
}
