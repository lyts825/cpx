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

	"cpx/internal/model"
)

const (
	defaultFetchTimeout     = 30 * time.Second
	defaultFetchConcurrency = 4
	maxFetchRedirects       = 5
	maxETagLength           = 1024
)

var (
	ErrDownloadNotFound = errors.New("DOWNLOAD_NOT_FOUND: object missing from all download candidates")
	errDownloadPolicy   = errors.New("DOWNLOAD_CONFIGURATION: request refused by transport policy")
)

// TransportOptions controls explicit registry requests. Authorization returns
// an HTTP Authorization header for an exact HTTPS origin or an empty string.
// Progress receives serialized updates and must return without calling Fetch.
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

// FetchRequest describes one object. Use SHA256 whenever a wire digest is
// available. Without it, the caller must validate the staged bytes separately.
// PartialPath is available for pinned downloads when the caller holds the
// same object lease for every writer; its .json sidecar is managed by Fetch.
// IfNoneMatch requires a single candidate and a caller-owned verified copy.
type FetchRequest struct {
	URLs        []string
	SHA256      string
	MaxBytes    int64
	AllowEmpty  bool
	IfNoneMatch string
	PartialPath string
	Label       string
}

type FetchResult struct {
	SHA256      string
	Size        int64
	ETag        string
	NotModified bool
}

type FetchProgress struct {
	Label      string
	Downloaded int64
	Total      int64 // -1 when the server did not announce the size.
	Done       bool  // The transfer and any required wire digest check succeeded.
}

// Transport shares connections and limits concurrent transfers. It has no
// cookie jar and uses the OS trust store, optionally supplemented by CABundle.
type Transport struct {
	client   http.Client
	options  TransportOptions
	slots    chan struct{}
	progress sync.Mutex
}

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

// TransportOrigin canonicalizes an HTTP(S) URL's origin for credential lookup.
func TransportOrigin(value string) (string, error) {
	if model.ValidateSourceURL(value) != nil {
		return "", errDownloadPolicy
	}
	u, _ := url.Parse(value)
	return fetchOrigin(u), nil
}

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

func (t *Transport) validURL(value string) bool {
	return model.ValidateSourceURL(value) == nil && (t.options.AllowInsecure || strings.HasPrefix(value, "https://"))
}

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
		// net/http can forward sensitive headers to subdomains and include
		// an original signed URL as Referer. Strip these on our own terms.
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
			// Even when an insecure hop is explicitly allowed, avoid sending
			// queries or previous representation validators in clear text.
			next.URL.RawQuery = ""
			next.URL.ForceQuery = false
		} else {
			part.setRange(next)
		}
		return nil
	}
	return client.Do(req)
}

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

func responseFetchETag(resp *http.Response) string {
	values := resp.Header.Values("ETag")
	if len(values) == 1 && validFetchETag(values[0]) {
		return values[0]
	}
	return ""
}
