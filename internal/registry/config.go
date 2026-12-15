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

	"cpx/internal/model"
)

// Config holds registry acquisition settings from the root manifest and the
// user's configuration. Environment credentials are read only on request.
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

type mirrorRule struct {
	from *url.URL
	to   *url.URL
}

type userRegistry struct {
	model.Registry
	TokenEnv           *string           `toml:"token-env"`
	TrustedKeys        map[string]string `toml:"trusted-keys"`
	RequireSignature   *bool             `toml:"require-signature"`
	SignatureThreshold *int              `toml:"signature-threshold"`
}

type userTransport struct {
	Timeout       *string `toml:"timeout"`
	MaxConcurrent *int    `toml:"max-concurrent"`
	Retries       *int    `toml:"retries"`
	CABundle      *string `toml:"ca-bundle"`
	Proxy         *string `toml:"proxy"`
	AllowInsecure *bool   `toml:"allow-insecure"`
}

type userRegistryFile struct {
	DefaultRegistry *string                 `toml:"default-registry"`
	Offline         *bool                   `toml:"offline"`
	Registries      map[string]userRegistry `toml:"registries"`
	Mirrors         map[string]string       `toml:"mirrors"`
	Transport       userTransport           `toml:"transport"`
}

type credentialBinding struct {
	origin string
	env    string
}

const officialRegistryName = "cpx"

// Release builds may supply the official HTTPS endpoint and raw base64
// Ed25519 public key together at link time.
var officialRegistryURL, officialRegistryKey string

// LoadConfig merges the default user file, root manifest and environment
// overrides in this order. It performs only local filesystem reads.
func LoadConfig(project *model.Manifest) (Config, error) {
	userPath := ""
	if dir, err := os.UserConfigDir(); err == nil {
		userPath = filepath.Join(dir, "cpx-team", "registries.toml")
	}
	return loadRegistryConfig(project, userPath, os.Getenv("CPX_REGISTRY_CONFIG"), os.Getenv("CPX_MIRROR"), os.Getenv("CPX_REGISTRY_DIR"))
}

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
			return Config{}, fmt.Errorf("CPX_MIRROR must specify a FROM=TO URL prefix mapping")
		}
		if err := mergeRegistryRoutes(config.Registries, mirrors, nil, map[string]string{from: to}); err != nil {
			return Config{}, fmt.Errorf("CPX_MIRROR: %w", err)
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
	config.mirrors = slices.Collect(maps.Values(mirrors))
	slices.SortFunc(config.mirrors, func(a, b mirrorRule) int {
		if length := len(b.from.Path) - len(a.from.Path); length != 0 {
			return length
		}
		return strings.Compare(a.from.String(), b.from.String())
	})
	return config, nil
}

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

func (c Config) RegistryDir(override string) string {
	if override != "" {
		return override
	}
	return c.localDir
}

// TrustFor returns only the independent policy from the user's configuration.
func (c Config) TrustFor(name string) SignaturePolicy {
	return c.trust[strings.ToLower(name)]
}

// RewriteURL replaces the longest URL prefix on an origin and path boundary.
// Query parameters stay at their original origin.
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

var credentialVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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
