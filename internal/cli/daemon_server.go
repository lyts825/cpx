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

	"cpx/internal/actioncache"
	"cpx/internal/platform"
	"cpx/internal/version"
)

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

// Do not import a caller's environment into the long-lived process. If the
// user's build inputs differ, require a fresh process or an ordinary build.
func daemonEnvironment() string {
	h := sha256.New()
	for _, key := range []string{"PATH", "CC", "CXX", "PATHEXT", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME",
		"CPX_REGISTRY_CONFIG", "CPX_REGISTRY_DIR", "CPX_MIRROR", "CPX_TOOLCHAIN_SOURCE", "CPX_WASI_SDK", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		fmt.Fprintf(h, "%s=%s\x00", key, os.Getenv(key))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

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
	// A crash can leave a socket inode. The private directory and lifetime
	// lease are required even if no process currently accepts connections.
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

type daemonBuildKey struct{}
type daemonBuild struct{ dir, cache string }

func (s *daemonServer) build(ctx context.Context, req daemonRequest, conn net.Conn) error {
	if req.Identity != s.identity || req.Environment != daemonEnvironment() {
		return fmt.Errorf("DAEMON_UNAVAILABLE: 常驻服务使用的发行文件或编译环境已变化，请先执行 cpx daemon stop 和 cpx daemon start")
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
	// A client sends exactly one frame. EOF while building means cancellation.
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
	var mu sync.Mutex
	return inv.RunContext(ctx, daemonWriter{conn, &mu, stdoutFrame}, daemonWriter{conn, &mu, stderrFrame})
}

// Resolve caller-relative CLI paths without changing the process directory.
func (b daemonBuild) apply(o *options) error {
	if o.values["daemon"] == "" {
		return usageError("缺少 --daemon")
	}
	delete(o.values, "daemon")
	o.values["cache-dir"] = b.cache
	for _, name := range []string{"project", "registry-dir"} {
		value := o.values[name]
		if name == "registry-dir" && value == "" {
			value = os.Getenv("CPX_REGISTRY_DIR")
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
	for _, name := range []string{"CPX_REGISTRY_CONFIG", "CPX_WASI_SDK", "CPX_TOOLCHAIN_SOURCE"} {
		value := os.Getenv(name)
		if value != "" && !filepath.IsAbs(value) && !(name == "CPX_TOOLCHAIN_SOURCE" && strings.HasPrefix(value, "https://")) {
			return usageError("使用常驻服务时请将 %s 设为绝对路径", name)
		}
	}
	return nil
}
