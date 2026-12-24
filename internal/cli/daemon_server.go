package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
	"kaede/internal/version"
)

// daemonServer 保存一次服务进程的监听器、认证密钥和跨请求复用的头文件缓存。
// mu 保护状态与停止流程，slots 限制并发构建数。
type daemonServer struct {
	endpoint             daemonEndpoint
	listener             net.Listener
	key                  [32]byte
	executable, identity string
	headers              actioncache.HeaderCache
	mu                   sync.Mutex
	status               daemonStatus
	stopping             bool
	workers              sync.WaitGroup
	slots                chan struct{}
}

// daemonIdentity 用发行系列、版本、程序路径及文件元数据识别客户端和常驻服务的差异。
// 该标记用于检测更换发行文件，不校验文件内容。
func daemonIdentity(exe string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	label := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", version.Edition, version.String(), exe, info.Size(), info.ModTime().UnixNano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(label))), nil
}

// daemonEnvironment 按固定顺序汇总影响工具选择、仓库和网络访问的环境变量。
// 服务只比较摘要，不把客户端的环境写入常驻进程。
func daemonEnvironment() string {
	h := sha256.New()
	for _, key := range []string{"PATH", "CC", "CXX", "PATHEXT", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME",
		"KAEDE_REGISTRY_CONFIG", "KAEDE_REGISTRY_DIR", "KAEDE_MIRROR", "KAEDE_TOOLCHAIN_SOURCE", "KAEDE_WASI_SDK", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		fmt.Fprintf(h, "%s=%s\x00", key, os.Getenv(key))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// serve 为当前端点持有独占租约，创建监听器和本次实例的密钥。
// 退出时先等待已接受的连接结束，再清理密钥并释放租约。
func (e daemonEndpoint) serve(ctx context.Context, exe string) (resultErr error) {
	release, acquired, err := platform.TryLeaseFile(e.lease, platform.ExclusiveLease)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("DAEMON_UNAVAILABLE: 当前缓存已有常驻服务")
	}
	defer releaseAfter(&resultErr, release)
	identity, err := daemonIdentity(exe)
	if err != nil {
		return err
	}
	// 崩溃可能留下套接字路径。即使没有进程在监听，也要先确认私有目录并取得生命周期租约，
	// 且不能删除该位置的普通文件。
	if info, err := os.Lstat(e.socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 && (runtime.GOOS != "windows" || info.Mode()&os.ModeIrregular == 0) {
			return fmt.Errorf("unexpected file at %s", e.socket)
		}
		if err := platform.Remove(e.socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", e.socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	s := daemonServer{endpoint: e, executable: exe, identity: identity, listener: ln, slots: make(chan struct{}, min(4, runtime.GOMAXPROCS(0))),
		status: daemonStatus{Running: true, PID: os.Getpid(), Edition: version.Edition, Version: version.String(), Cache: e.cache, Started: time.Now().UTC()}}
	rand.Read(s.key[:])
	if err := platform.WriteFile(e.key, s.key[:], 0600); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.Remove(e.key)) }()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	// 连接数量与构建并行度分别受限，认证和查询请求无需占用构建名额，连接过多时直接关闭新连接。
	peers := make(chan struct{}, 32)
	var requests sync.WaitGroup
	defer requests.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case peers <- struct{}{}:
			requests.Go(func() {
				defer func() { <-peers }()
				defer conn.Close()
				s.handle(ctx, conn)
			})
		default:
			conn.Close()
		}
	}
}

// handle 在限定时间内完成认证并读取一条请求。执行阶段解除握手时限，
// 最终通过独立响应帧返回状态或诊断。
func (s *daemonServer) handle(ctx context.Context, conn net.Conn) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := authenticateDaemon(conn, s.key[:], true); err != nil {
		return
	}
	kind, data, err := receiveFrame(conn, maxRequest)
	if err != nil || kind != requestFrame {
		return
	}
	var req daemonRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	var response daemonResponse
	switch req.Operation {
	case "status", "stop":
		s.mu.Lock()
		if req.Operation == "stop" {
			// 与构建登记共用同一把锁。设为停止后新构建无法再加入等待组，
			// 因此可以在解锁后等待已有构建完成。
			s.stopping = true
			s.listener.Close()
		}
		s.mu.Unlock()
		if req.Operation == "stop" {
			s.workers.Wait()
		}
		s.mu.Lock()
		status := s.status
		status.Running = !s.stopping
		s.mu.Unlock()
		status.Headers, status.Reused = s.headers.Stats()
		response.Status = &status
	case "build":
		response = responseFor(s.build(ctx, req, conn))
	default:
		response = responseFor(usageError("常驻服务只接受 build、status 和 stop"))
	}
	data, err = json.Marshal(response)
	if err != nil || len(data) > maxResponse {
		data, _ = json.Marshal(responseFor(fmt.Errorf("DAEMON_UNAVAILABLE: 构建结果过大，请使用普通构建查看诊断")))
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = sendFrame(conn, responseFrame, data)
}

// daemonBuildKey 标识上下文内由服务端注入的构建请求，防止普通命令误用守护进程的路径规则。
type daemonBuildKey struct{}

// daemonBuild 保存请求发起时的绝对工作目录和当前服务实际绑定的缓存目录。
type daemonBuild struct{ dir, cache string }

// build 核实客户端身份和编译环境，登记构建后等待并发名额。复用内存中的头文件缓存，
// 其他执行逻辑仍由普通命令入口处理。
func (s *daemonServer) build(ctx context.Context, req daemonRequest, conn net.Conn) error {
	if req.Identity != s.identity || req.Environment != daemonEnvironment() {
		return fmt.Errorf("DAEMON_UNAVAILABLE: 常驻服务使用的发行文件或编译环境已变化，请先执行 kaede daemon stop 和 kaede daemon start")
	}
	if !filepath.IsAbs(req.Dir) {
		return usageError("常驻构建需要绝对工作目录")
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return fmt.Errorf("DAEMON_UNAVAILABLE: 服务正在停止")
	}
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.workers.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 客户端只应发送一帧请求。等待或构建期间再次读到数据或连接关闭，都应取消该请求，
	// 避免客户端退出后构建继续占用资源。
	go func() {
		var b [1]byte
		_, _ = conn.Read(b[:])
		cancel()
	}()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	s.status.Active++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.status.Active--; s.status.Builds++; s.mu.Unlock() }()
	ctx = actioncache.WithHeaderCache(ctx, &s.headers)
	ctx = context.WithValue(ctx, daemonBuildKey{}, daemonBuild{req.Dir, s.endpoint.cache})
	inv := Invocation{Args: append([]string{"build"}, req.Args...), JSON: req.DiagnosticJSON, ResultJSON: req.ResultJSON, Color: req.Color, Executable: s.executable}
	// 标准输出和错误输出共享连接，两个写入器共用一把锁，确保帧头与数据连续写出。
	var mu sync.Mutex
	return inv.RunContext(ctx, daemonWriter{conn, &mu, stdoutFrame}, daemonWriter{conn, &mu, stderrFrame})
}

// apply 用客户端的工作目录解释相对路径并固定服务的缓存目录。整个过程不切换进程工作目录，
// 其他并发请求不受影响。
func (b daemonBuild) apply(o *options) error {
	if o.values["daemon"] == "" {
		return usageError("缺少 --daemon")
	}
	delete(o.values, "daemon")
	o.values["cache-dir"] = b.cache
	for _, name := range []string{"project", "registry-dir"} {
		value := o.values[name]
		if name == "registry-dir" && value == "" {
			value = os.Getenv("KAEDE_REGISTRY_DIR")
			if value == "" {
				continue
			}
		}
		if !filepath.IsAbs(value) {
			if filepath.VolumeName(value) != "" || runtime.GOOS == "windows" && len(value) > 0 && os.IsPathSeparator(value[0]) {
				return usageError("请使用完整的 --%s 路径", name)
			}
			value = filepath.Join(b.dir, value)
		}
		o.values[name] = value
	}
	// 这些环境变量在常驻进程内读取，无法靠客户端目录安全还原相对路径。
	// 工具链源还允许明确的 HTTPS 地址。
	for _, name := range []string{"KAEDE_REGISTRY_CONFIG", "KAEDE_WASI_SDK", "KAEDE_TOOLCHAIN_SOURCE"} {
		value := os.Getenv(name)
		if value != "" && !filepath.IsAbs(value) && !(name == "KAEDE_TOOLCHAIN_SOURCE" && strings.HasPrefix(value, "https://")) {
			return usageError("使用常驻服务时请将 %s 设为绝对路径", name)
		}
	}
	return nil
}
