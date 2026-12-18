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

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/version"
)

// daemonEndpoint 保存当前用户专用的 AF_UNIX 套接字、密钥和生命周期租约路径。
// 工作区和缓存均不提供连接凭据，服务无需监听 TCP 端口。
type daemonEndpoint struct {
	dir, socket, key, lease, cache string
}

// localEndpoint 按用户配置目录、发行系列和缓存路径派生本机端点。
// Windows 下统一缓存路径大小写，避免同一目录启动多个实例。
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
	id := sha256.Sum256([]byte(config + "\x00" + version.Edition + "\x00" + label))
	name := fmt.Sprintf("d-%x", id[:12])
	parent := filepath.Join(config, "cpx")
	dir := filepath.Join(parent, name)
	if len(filepath.Join(dir, "s")) >= 107 {
		// Windows 和 Linux 的路径套接字长度受限。配置目录过长时改用较短的临时路径，
		// 仍需检查目录是否属于当前用户。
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
type daemonRequest struct {
	Operation                         string
	Args                              []string
	Dir, Environment, Identity, Color string
	DiagnosticJSON, ResultJSON        bool
}

// daemonStatus 描述进程与缓存归属，以及当前并发构建数、累计处理次数和预处理结果复用情况。
type daemonStatus struct {
	Running bool      `json:"running"`
	Edition string    `json:"edition"`
	Version string    `json:"version"`
	Cache   string    `json:"cache_dir"`
	PID     int       `json:"pid,omitempty"`
	Started time.Time `json:"started,omitempty,omitzero"`
	Active  int       `json:"active"`
	Builds  uint64    `json:"builds"`
	Headers int       `json:"headers"`
	Reused  uint64    `json:"headers_reused"`
}

// daemonResponse 保存请求的最终状态或可重建的诊断信息。
// 标准输出和错误输出经各自的帧实时传输。
type daemonResponse struct {
	Status                               *daemonStatus `json:",omitempty"`
	Code, Message, Hint, Target, Subject string
	Compatibility                        *model.PrebuiltMismatch `json:",omitempty"`
}

// responseFor 从原始错误链中提取可序列化的分类、建议、目标及预编译冲突信息，
// 空错误生成成功响应。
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
type daemonCompatibility struct {
	message string
	cause   *model.PrebuiltMismatch
}

// Error 返回服务端提供的完整文本，保留其上下文描述。
func (e *daemonCompatibility) Error() string { return e.message }

// Unwrap 让客户端能通过 errors.As 提取原预编译冲突字段。
func (e *daemonCompatibility) Unwrap() error { return e.cause }

// authenticateDaemon 在传输构建参数或输出前，双方用本次服务实例的密钥相互认证。
// 每次连接都使用新的随机数，防止旧响应被重复使用。
func authenticateDaemon(conn net.Conn, key []byte, server bool) error {
	if len(key) != 32 {
		return errors.New("invalid service key")
	}
	var clientNonce, serverNonce, proof [32]byte
	// 将协议版本、角色和双方随机数按固定顺序纳入 HMAC，客户端与服务端不能直接互换各自的证明。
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

// 每帧区分操作请求、两个输出通道和终结响应。请求与返回数据使用不同的接收上限。
const (
	requestFrame byte = iota + 1
	stdoutFrame
	stderrFrame
	responseFrame
	maxRequest  = 1 << 20
	maxResponse = 16 << 20
)

// sendFrame 写入一字节类型和四字节大端长度，再发送载荷。
// 共享连接的调用方须保证整帧写入期间没有其他写入者插入。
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
func receiveFrame(conn net.Conn, limit uint32) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > limit {
		return 0, nil, errors.New("oversized service frame")
	}
	data := make([]byte, n)
	_, err := io.ReadFull(conn, data)
	return hdr[0], data, err
}

// daemonWriter 将一个输出流适配为带类型的帧写入器，同一连接上的所有输出流共用互斥锁。
type daemonWriter struct {
	conn net.Conn
	mu   *sync.Mutex
	kind byte
}

// Write 将一次写入分成至多 64 KiB 的数据帧并逐帧设置期限。
// 发送失败时只计入已成功发送的完整帧。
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
var errDaemonStopped = errors.New("本机常驻构建服务未运行")

// call 建立一次性连接并完成双向认证，转发两路输出直到收到最终响应。
// 调用方取消时主动关闭连接，使服务端停止对应构建。
func (e daemonEndpoint) call(ctx context.Context, req daemonRequest, out, errOut io.Writer) (daemonResponse, error) {
	var result daemonResponse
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
