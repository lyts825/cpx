package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"kaede/internal/model"
)

// 默认超时和并发数适用于同一个传输实例。重定向次数和 ETag 长度另设硬上限。
const (
	defaultFetchTimeout     = 30 * time.Second
	defaultFetchConcurrency = 4
	maxFetchRedirects       = 5
	maxETagLength           = 1024
)

// 区分所有候选均未提供对象与请求违反传输策略，前者允许调用方按对象缺失处理。
var (
	ErrDownloadNotFound = errors.New("DOWNLOAD_NOT_FOUND: object missing from all download candidates")
	errDownloadPolicy   = errors.New("DOWNLOAD_CONFIGURATION: request refused by transport policy")
)

// TransportOptions 控制显式仓库请求。Authorization 按精确 HTTPS 来源返回请求头值，
// 空串表示不发送凭据。进度回调串行执行，回调内不能再次调用 Fetch。
type TransportOptions struct {
	AllowInsecure bool
	Authorization func(origin string) (string, error)
	Timeout       time.Duration
	MaxConcurrent int
	Retries       int
	CABundle      string
	Proxy         string
	Progress      func(FetchProgress)
}

// FetchRequest 描述单个待获取对象。有传输摘要时应传入 SHA256，
// 否则由调用方另行验证暂存字节。
// 断点续传要求固定摘要，且所有写入方共用同一对象租约，配套的 .json 文件由 Fetch 管理。
// IfNoneMatch 仅适用于单个候选地址，调用方须保留已核实的本地副本。
type FetchRequest struct {
	URLs        []string
	SHA256      string
	MaxBytes    int64
	AllowEmpty  bool
	IfNoneMatch string
	PartialPath string
	Label       string
}

// FetchResult 描述实际传输的摘要、长度和可复用验证器。
// NotModified 为真时使用调用方已有的副本，暂存路径没有新文件。
type FetchResult struct {
	SHA256      string
	Size        int64
	ETag        string
	NotModified bool
}

// FetchProgress 报告一个对象的累计下载量。断点续传时计数从已保存的前缀长度开始。
type FetchProgress struct {
	Label      string
	Downloaded int64
	Total      int64 // 服务端未声明总长度时为 -1。
	Done       bool  // 传输以及要求的字节摘要检查均已成功。
}

// Transport 复用 HTTP 连接并限制同时传输的对象数量。不保存 Cookie，默认使用系统信任库，
// 可通过 CABundle 追加证书。
type Transport struct {
	client   http.Client
	options  TransportOptions
	slots    chan struct{}
	progress sync.Mutex
}

// NewTransport 校验重试与并发边界，为零值超时和并发度填入默认值。禁用 HTTP 自动解压，
// 确保后续直接校验传输字节。
func NewTransport(options TransportOptions) (*Transport, error) {
	if options.Timeout < 0 || options.MaxConcurrent < 0 || options.MaxConcurrent > 128 ||
		options.Retries < 0 || options.Retries > 10 {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid timeout, concurrency or retry limit")
	}
	if options.Timeout == 0 {
		options.Timeout = defaultFetchTimeout
	}
	if options.MaxConcurrent == 0 {
		options.MaxConcurrent = defaultFetchConcurrency
	}
	tlsConfig, err := fetchTLS(options.CABundle)
	if err != nil {
		return nil, err
	}
	proxy, err := fetchProxy(options.Proxy)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                  proxy,
		DialContext:            (&net.Dialer{Timeout: options.Timeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    options.Timeout,
		ResponseHeaderTimeout:  options.Timeout,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		MaxIdleConns:           options.MaxConcurrent * 2,
		IdleConnTimeout:        60 * time.Second,
	}
	return &Transport{
		client:  http.Client{Transport: transport, Timeout: options.Timeout},
		options: options,
		slots:   make(chan struct{}, options.MaxConcurrent),
	}, nil
}

// fetchTLS 要求 TLS 1.2 或更新版本。自定义 CA 文件须为受限大小的常规文件，
// 打开后复核身份，再将有效 PEM 证书追加到系统证书池。
func fetchTLS(caBundle string) (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if caBundle == "" {
		return config, nil
	}
	const maxCABundle = 8 << 20
	expected, err := os.Stat(caBundle)
	if err != nil || !expected.Mode().IsRegular() || expected.Size() == 0 || expected.Size() > maxCABundle {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle must be a regular PEM file of at most 8 MiB")
	}
	file, err := os.Open(caBundle)
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot open the CA bundle")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle changed before opening")
	}
	pem, err := readFetchLimit(file, maxCABundle)
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot read the CA bundle")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot load system certificates")
	}
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle contains no valid PEM certificates")
	}
	config.RootCAs = roots
	return config, nil
}

// fetchProxy 空配置沿用环境代理，direct 禁用代理，其余值须是合法的 HTTP 或 HTTPS 源地址。
func fetchProxy(value string) (func(*http.Request) (*url.URL, error), error) {
	switch value {
	case "":
		return http.ProxyFromEnvironment, nil
	case "direct":
		return nil, nil
	}
	if model.ValidateSourceURL(value) != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid HTTP proxy URL")
	}
	proxy, _ := url.Parse(value)
	if proxy.ForceQuery || proxy.RawQuery != "" || (proxy.Path != "" && proxy.Path != "/") {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: HTTP proxy URL must contain only an origin")
	}
	return http.ProxyURL(proxy), nil
}

// TransportOrigin 验证 HTTP 或 HTTPS URL 并提取规范化来源，
// 凭据按协议、主机和有效端口共同匹配。
func TransportOrigin(value string) (string, error) {
	if model.ValidateSourceURL(value) != nil {
		return "", errDownloadPolicy
	}
	u, _ := url.Parse(value)
	return fetchOrigin(u), nil
}

// fetchOrigin 统一主机大小写和 IPv6 表示，省去协议默认端口，
// 非默认端口转换为规范的十进制形式。
func fetchOrigin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
		host = "[" + ip.String() + "]"
	}
	port := u.Port()
	if port != "" {
		number, _ := strconv.Atoi(port)
		if (u.Scheme == "https" && number != 443) || (u.Scheme == "http" && number != 80) {
			host += ":" + strconv.Itoa(number)
		}
	}
	return u.Scheme + "://" + host
}

// validURL 在通用来源地址规则之外，默认要求 HTTPS。
// 只有显式设置 AllowInsecure 时才接受 HTTP。
func (t *Transport) validURL(value string) bool {
	return model.ValidateSourceURL(value) == nil && (t.options.AllowInsecure || strings.HasPrefix(value, "https://"))
}

// request 构造不经透明解压的 GET 请求，为本次调用单独设置重定向策略。
// 每次跳转都重新判断目标、敏感头和续传范围。
func (t *Transport) request(ctx context.Context, value, validator string, part fetchPartial) (*http.Response, error) {
	if !t.validURL(value) {
		return nil, errDownloadPolicy
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, value, nil)
	if err != nil {
		return nil, errDownloadPolicy
	}
	if t.options.Authorization != nil && req.URL.Scheme == "https" {
		auth, err := t.options.Authorization(fetchOrigin(req.URL))
		if err != nil || strings.ContainsFunc(auth, func(r rune) bool { return r < ' ' || r > '~' }) {
			return nil, errDownloadPolicy
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}
	req.Header.Set("Accept-Encoding", "identity")
	if validator != "" {
		req.Header.Set("If-None-Match", validator)
	}
	part.setRange(req)
	client := t.client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		last := via[len(via)-1]
		if len(via) > maxFetchRedirects || !t.validURL(next.URL.String()) {
			return errDownloadPolicy
		}
		// net/http 可能向子域转发敏感头，还可能在 Referer 中带入原始签名地址。先清除这些字段，
		// 只有来源完全相同时才恢复授权头。
		next.Header.Del("Referer")
		next.Header.Del("Cookie")
		next.Header.Del("Proxy-Authorization")
		next.Header.Del("Authorization")
		if auth := last.Header.Get("Authorization"); auth != "" && fetchOrigin(last.URL) == fetchOrigin(next.URL) {
			next.Header.Set("Authorization", auth)
		}
		next.Header.Del("If-None-Match")
		next.Header.Del("If-Range")
		next.Header.Del("Range")
		if last.URL.Scheme == "https" && next.URL.Scheme == "http" {
			// 即使策略允许转向明文 HTTP，也不能带上查询参数或上一个响应的验证器。
			next.URL.RawQuery = ""
			next.URL.ForceQuery = false
		} else {
			part.setRange(next)
		}
		return nil
	}
	return client.Do(req)
}

// validFetchETag 检查 ETag 的长度、可选弱标记、双引号和内部字节。
// 通过此检查的弱标签仍不能用于续传。
func validFetchETag(value string) bool {
	if len(value) > maxETagLength {
		return false
	}
	value = strings.TrimPrefix(value, "W/")
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for i := 1; i < len(value)-1; i++ {
		if ch := value[i]; ch < 0x21 || ch == '"' || ch == 0x7f {
			return false
		}
	}
	return true
}

// responseFetchETag 仅接受唯一且格式合法的 ETag，
// 多个或无效的响应值视为没有可复用的验证器。
func responseFetchETag(resp *http.Response) string {
	values := resp.Header.Values("ETag")
	if len(values) == 1 && validFetchETag(values[0]) {
		return values[0]
	}
	return ""
}
