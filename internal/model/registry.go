package model

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// Registry 把逻辑注册表名映射到稀疏索引入口，省略 Kind 时也使用 sparse。
type Registry struct {
	Kind string `toml:"kind,omitempty"`
	URL  string `toml:"url"`
}

// ValidateRegistryRoutes 仅校验路由语法和规范化后的重名冲突。
// 能否访问 HTTP 地址由本机传输策略决定。
func ValidateRegistryRoutes(registries map[string]Registry, mirrors map[string]string) error {
	names := make(map[string]bool, len(registries))
	for _, name := range sortedKeys(registries) {
		if !ValidName(name) {
			return fmt.Errorf("registries: invalid registry name")
		}
		folded := strings.ToLower(name)
		if names[folded] {
			return fmt.Errorf("registries.%s: duplicate registry name", name)
		}
		names[folded] = true
		entry := registries[name]
		if entry.Kind != "" && entry.Kind != "sparse" {
			return fmt.Errorf("registries.%s.kind: expected sparse", name)
		}
		if _, err := RegistryURL(entry.URL); err != nil {
			return fmt.Errorf("registries.%s.url: %w", name, err)
		}
	}
	prefixes := make(map[string]bool, len(mirrors))
	for _, from := range sortedKeys(mirrors) {
		prefix, err := RegistryURL(from)
		if err != nil {
			return fmt.Errorf("mirrors: invalid source prefix: %w", err)
		}
		if _, err := RegistryURL(mirrors[from]); err != nil {
			return fmt.Errorf("mirrors: invalid destination prefix: %w", err)
		}
		key := prefix.String()
		if prefixes[key] {
			return fmt.Errorf("mirrors: duplicate URL prefix")
		}
		prefixes[key] = true
	}
	return nil
}

// RegistryURL 规范化注册表或镜像的基址，统一主机名、IP 写法和默认端口。
// 基址必须能安全地追加对象路径，因此不接受凭据、查询参数或片段。
func RegistryURL(raw string) (*url.URL, error) {
	badURL := fmt.Errorf("expected a normalized HTTP or HTTPS base URL without credentials, query or fragment")
	if err := ValidateSourceURL(raw); err != nil {
		return nil, badURL
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.ForceQuery || parsed.RawQuery != "" {
		return nil, badURL
	}
	// 拒绝编码的斜杠、反斜杠和冗余路径段，避免镜像匹配与实际请求使用不同的路径边界。
	escaped := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(parsed.Path, "\\") || strings.Contains(parsed.Path, "//") {
		return nil, badURL
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	if parsed.Path != "" && path.Clean(parsed.Path) != parsed.Path {
		return nil, badURL
	}
	parsed.RawPath = ""
	host := strings.ToLower(parsed.Hostname())
	port, _ := strconv.Atoi(parsed.Port())
	if parsed.Scheme == "https" && port == 443 || parsed.Scheme == "http" && port == 80 {
		port = 0
	}
	ip, err := netip.ParseAddr(host)
	if err == nil {
		host = ip.String()
	}
	if port != 0 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	} else if ip.Is6() {
		host = "[" + host + "]"
	}
	parsed.Host = host
	return parsed, nil
}
