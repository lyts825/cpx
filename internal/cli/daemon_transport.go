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

// The endpoint and its credentials never come from a workspace or cache.
// A private AF_UNIX socket works on Linux and current Windows without TCP.
type daemonEndpoint struct {
	dir, socket, key, lease, cache string
}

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
	parent := filepath.Join(config, "cpx-team")
	dir := filepath.Join(parent, name)
	if len(filepath.Join(dir, "s")) >= 107 {
		// Windows and Linux both limit pathname sockets to 108 bytes.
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

type daemonRequest struct {
	Operation                         string
	Args                              []string
	Dir, Environment, Identity, Color string
	DiagnosticJSON, ResultJSON        bool
}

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

type daemonResponse struct {
	Status                               *daemonStatus `json:",omitempty"`
	Code, Message, Hint, Target, Subject string
	Compatibility                        *model.PrebuiltMismatch `json:",omitempty"`
}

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

type daemonCompatibility struct {
	message string
	cause   *model.PrebuiltMismatch
}

func (e *daemonCompatibility) Error() string { return e.message }
func (e *daemonCompatibility) Unwrap() error { return e.cause }

// Both peers prove possession of a new secret for this service instance
// before any build arguments or diagnostic data are sent. Nonces prevent replay.
func authenticateDaemon(conn net.Conn, key []byte, server bool) error {
	if len(key) != 32 {
		return errors.New("invalid service key")
	}
	var clientNonce, serverNonce, proof [32]byte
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

const (
	requestFrame byte = iota + 1
	stdoutFrame
	stderrFrame
	responseFrame
	maxRequest  = 1 << 20
	maxResponse = 16 << 20
)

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

type daemonWriter struct {
	conn net.Conn
	mu   *sync.Mutex
	kind byte
}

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

var errDaemonStopped = errors.New("本机常驻构建服务未运行")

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
