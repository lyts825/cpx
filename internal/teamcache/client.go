package teamcache

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"cpx/internal/platform"
)

// Access holds the policy lease and directory for one build, before any
// local cache writes or compiler preparation. Daemon requests never share it.
type Access struct {
	root           *os.Root
	release        func() error
	public         ed25519.PublicKey
	signer         ed25519.PrivateKey
	builder, local string
}

type Client struct {
	*Access
	toolchain               string
	hits, misses, published atomic.Uint64
}

type Stats struct {
	Builder    string `json:"builder_sha256"`
	Publishing bool   `json:"publishing"`
	Hits       uint64 `json:"hits"`
	Misses     uint64 `json:"misses"`
	Published  uint64 `json:"published"`
}

type clientKey struct{}

func FromContext(ctx context.Context) *Client {
	c, _ := ctx.Value(clientKey{}).(*Client)
	return c
}

func (c *Client) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}

func (access *Access) Client(toolchain string) (*Client, error) {
	toolchain = strings.TrimPrefix(toolchain, "sha256:")
	if !validSHA(toolchain) {
		return nil, errors.New("CONFIG_INVALID: Team 需要受管工具链摘要")
	}
	return &Client{Access: access, toolchain: toolchain}, nil
}

func Open(ctx context.Context, workspace, local string, publish bool) (_ *Access, resultErr error) {
	dir, release, err := state(ctx, platform.SharedLease)
	if err != nil {
		return nil, err
	}
	c := &Access{release: release, local: local}
	defer func() {
		if resultErr != nil {
			_ = c.Close()
		}
	}()
	p, err := loadPolicy(dir)
	if err != nil {
		return nil, err
	}
	if !p.Enabled {
		return nil, errors.New("CONFIG_INVALID: 请先运行 cpx team trust 或 cpx team init")
	}
	if publish && p.Role != publisher {
		return nil, errors.New("CONFIG_INVALID: 当前 Team 账户只读，不能使用 --publish-cache")
	}
	share, err := canonical(p.Directory)
	if err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: 无法打开 Team 共享目录: %w", err)
	}
	if share != p.Directory {
		return nil, errors.New("CONFIG_INVALID: Team 共享目录指向已改变")
	}
	for _, other := range []string{dir, local, workspace} {
		if err := separate(share, other); err != nil {
			return nil, err
		}
	}
	private, err := canonical(dir)
	if err != nil {
		return nil, err
	}
	for _, other := range []string{local, workspace} {
		if err := separate(private, other); err != nil {
			return nil, errors.New("CONFIG_INVALID: Team 信任目录须与工程和本机缓存分开")
		}
	}
	c.public, c.builder, err = identity(p.PublicKey)
	if err != nil {
		return nil, err
	}
	if publish {
		c.signer, err = signingKey(dir, false)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(c.signer.Public().(ed25519.PublicKey), c.public) {
			return nil, errors.New("CONFIG_INVALID: 本机签名密钥与 Team 构建者不匹配")
		}
	}
	c.root, err = os.OpenRoot(share)
	if err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: %w", err)
	}
	return c, nil
}

func (c *Access) Close() error {
	clear(c.signer)
	var err error
	if c.root != nil {
		err = c.root.Close()
	}
	return errors.Join(err, c.release())
}

func (c *Client) Builder() string  { return c.builder }
func (c *Client) Publishing() bool { return c.signer != nil }

func (c *Client) Stats() *Stats {
	return &Stats{Builder: c.builder, Publishing: c.Publishing(), Hits: c.hits.Load(), Misses: c.misses.Load(), Published: c.published.Load()}
}

// Readers never change the share. Keep only a bounded local incident record,
// never the untrusted payload, and fail this build without a fallback hit.
func (c *Client) reject(action Action, reason string) error {
	record := struct {
		Action  Action    `json:"action"`
		Builder string    `json:"builder_sha256"`
		Reason  string    `json:"reason"`
		Time    time.Time `json:"time"`
	}{action, c.builder, reason, time.Now().UTC()}
	raw, err := json.Marshal(record)
	if err == nil {
		path := filepath.Join(c.local, "diagnostics", "quarantine", "team", action.Key+".json")
		err = platform.WriteFile(path, raw, 0600)
	}
	failure := fmt.Errorf("ARTIFACT_UNTRUSTED: 已拒绝 Team 缓存动作 %s，%s", action.Key, reason)
	return errors.Join(failure, err)
}
