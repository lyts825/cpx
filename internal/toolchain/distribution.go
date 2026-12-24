package toolchain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"kaede/internal/platform"
)

// crossBundleSHA256 分别固定交叉编译归档、工具索引和完整目录树的 SHA-256，
// 均由发布流程在链接时注入。
var crossBundleSHA256, crossIndexSHA256, crossTreeSHA256 string

// crossRelease 仅在当前构建携带交叉编译索引时初始化，零值表示尚无对应发行资源。
var crossRelease distribution

// distribution 将归档及两种索引与各自的可信摘要配对。摘要由可执行文件携带，
// 项目、镜像、旁置文件及未验证的缓存都不能自行指定这些身份。
type distribution struct {
	archive, index, tree            string
	digest, indexDigest, treeDigest string
}

// distributionFor 按目标选择宿主或交叉编译发行数据。
// WASI 和 MSVC 由各自的打开路径单独处理。
func distributionFor(target string) distribution {
	if IsCross(target) {
		return crossRelease
	}
	return distribution{embeddedBundle, embeddedIndex, embeddedTree, bundleSHA256, indexSHA256, treeSHA256}
}

// IsCross 只识别与当前宿主不同的 Windows GNU 和 Linux GNU 原生目标，排除 WASI 与 MSVC。
func IsCross(target string) bool {
	return target != HostTarget() && (target == platform.WindowsTarget || target == platform.LinuxTarget)
}

// SupportsCross 要求目标属于交叉编译范围，且当前构建提供了格式有效的交叉工具链归档摘要。
func SupportsCross(target string) bool {
	return IsCross(target) && validDigest(crossRelease.digest)
}

// archiveName 按运行编译器的宿主系统与架构命名归档，交叉编译版本额外带有 cross 后缀。
func archiveName(target string) string {
	name := "cpx-toolchain-" + runtime.GOOS + "-" + runtime.GOARCH
	if IsCross(target) {
		name += "-cross"
	}
	return name + ".tar.zst"
}

// Source 指定从何处取得发行版已固定的归档。只有显式启用 Fetch 才能联网，
// 外部文件和内嵌归档共用安装租约与完整性检查。
type Source struct {
	Location string
	Fetch    bool
}

// open 依次考虑显式位置、环境变量和可执行文件所在目录。支持本地文件、目录或 HTTPS 基址，
// 返回的读取流由调用方关闭。
func (s Source) open(ctx context.Context, target string, size int64) (io.ReadCloser, error) {
	name := archiveName(target)
	location := cmp.Or(s.Location, os.Getenv("KAEDE_TOOLCHAIN_SOURCE"))
	if location == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		location = filepath.Dir(exe)
	}
	if strings.Contains(location, "://") {
		if !s.Fetch {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires kaede compiler prepare --target %s --fetch", name, target)
		}
		base, err := url.Parse(location)
		if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
			return nil, errors.New("CONFIG_INVALID: use an HTTPS toolchain base URL without credentials, query or fragment")
		}
		endpoint := base.JoinPath(name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, err
		}
		// 按发布时的原始字节核对长度和摘要，请求服务器不要另加传输内容编码。
		req.Header.Set("Accept-Encoding", "identity")
		client := http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" || r.URL.User != nil || len(via) >= 5 {
				return errors.New("invalid toolchain redirect")
			}
			return nil
		}}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("DOWNLOAD_FAILED: %w", err)
		}
		if resp.StatusCode != http.StatusOK || resp.ContentLength >= 0 && resp.ContentLength != size {
			resp.Body.Close()
			return nil, fmt.Errorf("DOWNLOAD_FAILED: %s returned %s (%d bytes, expected %d)", name, resp.Status, resp.ContentLength, size)
		}
		return resp.Body, nil
	}
	if info, err := os.Stat(location); err == nil && info.IsDir() {
		location = filepath.Join(location, name)
	}
	info, err := os.Stat(location)
	if err != nil {
		return nil, fmt.Errorf("TOOLCHAIN_MISSING: %s. Use kaede compiler prepare --target %s --source <directory> or --source <https-url> --fetch: %w", name, target, err)
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, fmt.Errorf("%w: expected a %d-byte toolchain archive at %s", ErrUntrusted, size, location)
	}
	return os.Open(location)
}

// payload 未显式指定替代位置时优先返回内嵌归档。外部归档按索引大小限制读取量，
// 并在安装前另行校验摘要。
func (m *index) payload(ctx context.Context) (string, error) {
	if m.release.archive != "" && m.source.Location == "" {
		return m.release.archive, nil
	}
	if m.ArchiveSize <= 0 || m.ArchiveSize > maxBundleSize {
		return "", fmt.Errorf("%w: invalid expected archive size", ErrUntrusted)
	}
	source, err := m.source.open(ctx, m.Target, m.ArchiveSize)
	if err != nil {
		return "", err
	}
	defer source.Close()
	var data strings.Builder
	data.Grow(int(m.ArchiveSize))
	// 多读一个字节以区分恰好达到预期大小与仍有尾随数据，也适用于没有声明响应长度的下载。
	r := io.LimitReader(source, m.ArchiveSize+1)
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		data.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if int64(data.Len()) != m.ArchiveSize {
		return "", fmt.Errorf("%w: incorrect toolchain archive length", ErrUntrusted)
	}
	return data.String(), nil
}
