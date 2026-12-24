// daemon_transport.go 定义常驻构建服务的本地 AF_UNIX 端点、消息结构、双向 HMAC 认证与分帧传输协议。
// daemon_transport.go defines the local AF_UNIX endpoint, wire messages, mutual HMAC authentication, and framed transport protocol for the build daemon.

package cli

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/version"
)

// daemonEndpoint 保存当前用户专用的 AF_UNIX 套接字、密钥和生命周期租约路径。
// 工作区和缓存均不提供连接凭据，服务无需监听 TCP 端口。
// daemonEndpoint stores per-user paths for the AF_UNIX socket, authentication key, and lifecycle lease so no TCP port or workspace credentials are needed.
type daemonEndpoint struct {
	dir    string // 当前用户私有的端点目录（配置目录或临时目录回退） / Private per-user endpoint directory (config dir or temp fallback).
	socket string // AF_UNIX 套接字文件路径（固定名为 s，以缩短路径长度） / AF_UNIX socket path (named s to stay under sun_path limits).
	key    string // 32 字节随机认证密钥文件（固定名为 auth，权限 0600） / 32-byte random auth key file (named auth, mode 0600).
	lease  string // 服务端持有的独占生命周期锁文件（固定名为 lock） / Exclusive lifecycle lease file held by the server (named lock).
	cache  string // 该服务实例绑定的全局缓存绝对路径 / Absolute cache directory bound to this daemon instance.
}

// localEndpoint 按用户配置目录、发行系列和缓存路径派生本机端点。
// Windows 下统一缓存路径大小写，避免同一目录启动多个实例。
// localEndpoint derives the local endpoint from the user config dir, edition, and cache path, lowercasing the path on Windows to avoid duplicate instances.
func localEndpoint(cache string) (daemonEndpoint, error) {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return daemonEndpoint{}, fmt.Errorf("CONFIG_INVALID: 无法定位用户配置目录")
	}
	cache, err = filepath.Abs(cache)
	if err != nil {
		return daemonEndpoint{}, err
	}
	label := filepath.Clean(cache)
	if runtime.GOOS == "windows" {
		label = strings.ToLower(label)
	}
	// 用配置目录、发行系列与缓存路径共同生成端点 ID，实现多版本/多缓存隔离。
	// Derive the endpoint ID from config dir, edition, and cache path to isolate editions and caches.
	id := sha256.Sum256([]byte(config + "\x00" + version.Edition + "\x00" + label))
	name := fmt.Sprintf("d-%x", id[:12])
	parent := filepath.Join(config, "kaede")
	dir := filepath.Join(parent, name)
	// sun_path 在 Linux/Windows 上受 108 字节（含结尾 NUL）限制，因此预留至多 106 字节。
	// sun_path is capped at 108 bytes including the trailing NUL on Linux/Windows, so keep the socket path under 107 bytes.
	if len(filepath.Join(dir, "s")) >= 107 {
		// 配置目录过长时改用较短的临时路径，仍需检查目录是否属于当前用户。
		// Fall back to a shorter temp directory when the config dir is too long, still validating ownership.
		dir = filepath.Join(os.TempDir(), "cpx-"+name)
		if !filepath.IsAbs(dir) || len(filepath.Join(dir, "s")) >= 107 {
			return daemonEndpoint{}, fmt.Errorf("CONFIG_INVALID: 本地套接字路径过长，请使用较短的用户临时目录")
		}
	} else if err := os.MkdirAll(parent, 0700); err != nil {
		return daemonEndpoint{}, err
	}
	if err := platform.PrivateDirectory(dir); err != nil {
		return daemonEndpoint{}, err
	}
	return daemonEndpoint{dir: dir, socket: filepath.Join(dir, "s"), key: filepath.Join(dir, "auth"), lease: filepath.Join(dir, "lock"), cache: cache}, nil
}

// daemonRequest 描述单次操作。构建请求传递原始命令参数和工作目录，
// 只发送环境及可执行文件的身份摘要。
// daemonRequest describes a single daemon operation; build requests carry raw args and cwd plus digests of the environment and executable identity.
type daemonRequest struct {
	Operation                  string   // 操作类型：build、status 或 stop / Operation name: build, status, or stop.
	Args                       []string // build 子命令之后的参数列表 / Arguments following the build subcommand.
	Dir                        string   // 客户端发起请求时的绝对工作目录 / Client's absolute working directory.
	Environment                string   // 客户端关键环境变量的 SHA-256 摘要 / SHA-256 digest of relevant client environment variables.
	Identity                   string   // 客户端可执行文件身份摘要（Edition/Version/路径/大小/mtime） / Client executable identity digest (edition, version, path, size, mtime).
	Color                      string   // 颜色输出模式 / Color output mode.
	DiagnosticJSON, ResultJSON bool     // 错误诊断与结果是否要求 JSON 格式 / Whether diagnostics and results request JSON output.
}

// daemonStatus 描述进程与缓存归属，以及当前并发构建数、累计处理次数和预处理结果复用情况。
// daemonStatus reports daemon ownership, active and completed build counts, and header preprocessing cache reuse stats.
type daemonStatus struct {
	Running bool      `json:"running"`                    // 服务是否仍在接受新请求 / Whether the daemon is accepting new requests.
	Edition string    `json:"edition"`                    // 发行系列标识 / Distribution edition identifier.
	Version string    `json:"version"`                    // 服务进程版本号 / Daemon process version string.
	Cache   string    `json:"cache_dir"`                  // 服务绑定的缓存目录绝对路径 / Absolute cache directory bound to the daemon.
	PID     int       `json:"pid,omitempty"`              // 服务进程 ID / Daemon process ID.
	Started time.Time `json:"started,omitempty,omitzero"` // 服务启动时间（UTC） / Daemon start timestamp in UTC.
	Active  int       `json:"active"`                     // 当前正在执行的构建数 / Number of currently running builds.
	Builds  uint64    `json:"builds"`                     // 累计已完成的构建数 / Total completed builds.
	Headers int       `json:"headers"`                    // 内存预处理缓存中的条目数 / Number of entries in the header cache.
	Reused  uint64    `json:"headers_reused"`             // 预处理缓存累计命中复用次数 / Total header cache reuse hits.
}

// daemonResponse 保存请求的最终状态或可重建的诊断信息。
// 标准输出和错误输出经各自的帧实时传输。
// daemonResponse holds the terminal status or reconstructible diagnostic payload; stdout and stderr stream in separate frames.
type daemonResponse struct {
	Status        *daemonStatus           `json:",omitempty"` // status/stop 操作返回的状态快照 / Status snapshot for status/stop operations.
	Code          string                  // 错误诊断码，空字符串表示成功 / Diagnostic error code; empty on success.
	Message       string                  // 原始错误文本 / Original error message text.
	Hint          string                  // 可选修复建议 / Optional remediation hint.
	Target        string                  // 若为 TargetError，记录目标三元组 / Target triple when wrapping a TargetError.
	Subject       string                  // 若为 TargetError，记录关联对象名称 / Subject name when wrapping a TargetError.
	Compatibility *model.PrebuiltMismatch `json:",omitempty"` // 若包含预编译不兼容原因，用于客户端还原结构化错误 / Structured prebuilt mismatch cause for client reconstruction.
}

// responseFor 从原始错误链中提取可序列化的分类、建议、目标及预编译冲突信息，
// 空错误生成成功响应。
// responseFor extracts serializable diagnostic code, hint, target context, and prebuilt mismatch details from err, returning an empty success response when err is nil.
func responseFor(err error) daemonResponse {
	if err == nil {
		return daemonResponse{}
	}
	code, _ := Classify(err)
	r := daemonResponse{Code: code, Message: err.Error(), Hint: ExtractHint(err, code)}
	var subject *TargetError
	if errors.As(err, &subject) {
		r.Target, r.Subject = subject.Triple, subject.Subject
	}
	errors.As(err, &r.Compatibility)
	return r
}

// result 在客户端恢复错误包装层次，
// 使远程构建失败沿用普通命令的退出码、目标上下文和提示格式。
// result reconstructs the wrapped error chain on the client so remote failures keep normal exit codes, target context, and hints.
func (r daemonResponse) result() error {
	if r.Code == "" {
		return nil
	}
	var err error = errors.New(r.Message)
	if r.Compatibility != nil {
		err = &daemonCompatibility{message: r.Message, cause: r.Compatibility}
	}
	if r.Target != "" {
		err = &TargetError{Triple: r.Target, Subject: r.Subject, cause: err}
	}
	return withHint(phase(r.Code, err), r.Hint)
}

// daemonCompatibility 在保留服务端完整诊断文本的同时暴露结构化预编译兼容性原因。
// daemonCompatibility preserves the server's full diagnostic message while exposing the structured prebuilt mismatch cause.
type daemonCompatibility struct {
	message string                  // 服务端返回的完整错误文本 / Full error message returned by the server.
	cause   *model.PrebuiltMismatch // 结构化预编译不兼容原因 / Structured prebuilt mismatch cause.
}

// Error 返回服务端提供的完整文本，保留其上下文描述。
// Error returns the full server-provided message text to preserve context.
func (e *daemonCompatibility) Error() string { return e.message }

// Unwrap 让客户端能通过 errors.As 提取原预编译冲突字段。
// Unwrap exposes the underlying PrebuiltMismatch for errors.As inspection.
func (e *daemonCompatibility) Unwrap() error { return e.cause }

// authenticateDaemon 在传输构建参数或输出前，双方用本次服务实例的密钥相互认证。
// 每次连接都使用新的随机数，防止旧响应被重复使用。
// authenticateDaemon performs mutual HMAC authentication using the per-instance key and fresh nonces before any request or output is exchanged.
func authenticateDaemon(conn net.Conn, key []byte, server bool) error {
	if len(key) != 32 {
		return errors.New("invalid service key")
	}
	var clientNonce, serverNonce, proof [32]byte
	// 将协议版本、角色和双方随机数按固定顺序纳入 HMAC，客户端与服务端不能直接互换各自的证明。
	// Bind protocol version, role, and both nonces into the HMAC so client and server proofs cannot be reflected.
	tag := func(role string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte("cpx-daemon/v1/" + role))
		mac.Write(clientNonce[:])
		mac.Write(serverNonce[:])
		return mac.Sum(nil)
	}
	check := func(role string) error {
		if _, err := io.ReadFull(conn, proof[:]); err != nil {
			return err
		}
		if !hmac.Equal(tag(role), proof[:]) {
			return errors.New("daemon authentication failed")
		}
		return nil
	}
	if server {
		if _, err := io.ReadFull(conn, clientNonce[:]); err != nil {
			return err
		}
		rand.Read(serverNonce[:])
		if _, err := conn.Write(append(serverNonce[:], tag("server")...)); err != nil {
			return err
		}
		return check("client")
	}
	rand.Read(clientNonce[:])
	if _, err := conn.Write(clientNonce[:]); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, serverNonce[:]); err != nil {
		return err
	}
	if err := check("server"); err != nil {
		return err
	}
	_, err := conn.Write(tag("client"))
	return err
}

// 协议帧格式：[1 字节帧类型][4 字节大端载荷长度][载荷字节]。
// 每帧区分操作请求、两个输出通道和终结响应。请求与返回数据使用不同的接收上限。
// Frame wire format: [1-byte kind][4-byte big-endian payload length][payload bytes], distinguishing request, output streams, and terminal response with separate size limits.
const (
	requestFrame  byte       = iota + 1 // 客户端发往服务端的单条 JSON 请求 / Single JSON request frame from client to server.
	stdoutFrame                         // 服务端实时回传的标准输出分片 / Streamed stdout chunk from server.
	stderrFrame                         // 服务端实时回传的标准错误分片 / Streamed stderr chunk from server.
	responseFrame                       // 服务端在任务结束时发送的终结 JSON 响应 / Terminal JSON response frame sent when the task finishes.
	maxRequest    = 1 << 20             // 单条请求帧最大 1 MiB / Maximum request frame size (1 MiB).
	maxResponse   = 16 << 20            // 单帧响应/输出最大 16 MiB / Maximum response or output frame size (16 MiB).
)

// sendFrame 写入一字节类型和四字节大端长度，再发送载荷。
// 共享连接的调用方须保证整帧写入期间没有其他写入者插入。
// sendFrame writes the 1-byte kind, 4-byte big-endian length, and payload; callers sharing a connection must serialize writes externally.
func sendFrame(conn net.Conn, kind byte, data []byte) error {
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(data)))
	if _, err := conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err := conn.Write(data)
	return err
}

// receiveFrame 先完整读出帧头并按调用方给出的上限检查长度，再分配缓冲区。
// 载荷被截断时返回读取错误。
// receiveFrame reads the header, validates the payload length against limit before allocating, and reads the full payload.
func receiveFrame(conn net.Conn, limit uint32) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	// 先读取并检验长度上限再分配缓冲区，防止畸形帧头触发过大内存分配。
	// Validate the declared length before allocating to prevent malformed headers from causing excessive allocations.
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > limit {
		return 0, nil, errors.New("oversized service frame")
	}
	data := make([]byte, n)
	_, err := io.ReadFull(conn, data)
	return hdr[0], data, err
}

// daemonWriter 将一个输出流适配为带类型的帧写入器，同一连接上的所有输出流共用互斥锁。
// daemonWriter adapts an output stream into a typed frame writer sharing a mutex across all streams on the same connection.
type daemonWriter struct {
	conn net.Conn    // 底层 Unix 域套接字连接 / Underlying Unix domain socket connection.
	mu   *sync.Mutex // 与其他输出流共享的写入互斥锁 / Shared write mutex serializing frame writes.
	kind byte        // 帧类型标识（stdoutFrame 或 stderrFrame） / Frame kind (stdoutFrame or stderrFrame).
}

// Write 将一次写入分成至多 64 KiB 的数据帧并逐帧设置期限。
// 发送失败时只计入已成功发送的完整帧。
// Write splits p into frames up to 64 KiB each with per-frame write deadlines, counting only fully sent frames on error.
func (w daemonWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sent := 0
	for len(p) > 0 {
		part := p[:min(len(p), 64<<10)]
		w.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if err := sendFrame(w.conn, w.kind, part); err != nil {
			return sent, err
		}
		sent += len(part)
		p = p[len(part):]
	}
	return sent, nil
}

// errDaemonStopped 区分服务尚未启动或无法连接与认证失败、协议异常等其他故障。
// errDaemonStopped distinguishes a stopped or unreachable daemon from authentication or protocol failures.
var errDaemonStopped = errors.New("本机常驻构建服务未运行")

// call 建立一次性连接并完成双向认证，转发两路输出直到收到最终响应。
// 调用方取消时主动关闭连接，使服务端停止对应构建。
// call opens a single-use connection, completes mutual auth, relays stdout/stderr until the terminal response arrives, and closes conn on ctx cancellation to abort server work.
func (e daemonEndpoint) call(ctx context.Context, req daemonRequest, out, errOut io.Writer) (daemonResponse, error) {
	var result daemonResponse
	// Lstat 确认密钥文件为普通文件且长度恰好 32 字节，防止读取符号链接或损坏凭据。
	// Lstat ensures the key file is a regular 32-byte file rather than a symlink or corrupted credential.
	info, err := os.Lstat(e.key)
	if errors.Is(err, os.ErrNotExist) {
		return result, errDaemonStopped
	}
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		return result, errors.New("invalid local service authentication file")
	}
	key, err := os.ReadFile(e.key)
	if err != nil {
		return result, err
	}
	data, err := json.Marshal(req)
	if err != nil || len(data) > maxRequest {
		return result, usageError("常驻构建请求过大")
	}
	dial := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dial.DialContext(ctx, "unix", e.socket)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, fmt.Errorf("%w: %v", errDaemonStopped, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := authenticateDaemon(conn, key, false); err != nil {
		return result, err
	}
	if err := sendFrame(conn, requestFrame, data); err != nil {
		return result, err
	}
	// 状态查询应快速返回。构建和停止可能需要等待任务完成，
	// 解除握手时限后由调用方上下文控制取消。
	// Status calls must finish quickly; build and stop clear the handshake deadline and rely on ctx for cancellation.
	if req.Operation != "status" {
		conn.SetDeadline(time.Time{})
	}
	for {
		kind, part, err := receiveFrame(conn, maxResponse)
		if err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, err
		}
		switch kind {
		case stdoutFrame:
			_, err = out.Write(part)
		case stderrFrame:
			_, err = errOut.Write(part)
		case responseFrame:
			if err := json.Unmarshal(part, &result); err != nil {
				return result, err
			}
			return result, result.result()
		default:
			return result, errors.New("invalid service reply")
		}
		if err != nil {
			return result, err
		}
	}
}
