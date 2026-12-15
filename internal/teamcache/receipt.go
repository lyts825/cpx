package teamcache

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"cpx/internal/platform"
)

const format = "cpx-team-action/v1"

// Action is computed locally, including dependency discovery. The share
// cannot supply a list of headers, command arguments or destination paths.
type Action struct {
	Key     string `json:"action_sha256"`
	Recipe  string `json:"recipe_sha256"`
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Profile string `json:"profile"`
}

type Object struct {
	Name   string `json:"name"`
	Digest string `json:"sha256"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
}

type receipt struct {
	Format    string   `json:"format"`
	Builder   string   `json:"builder_sha256"`
	Toolchain string   `json:"toolchain_sha256"`
	Action    Action   `json:"action"`
	Outputs   []Object `json:"outputs"`
}

type envelope struct {
	Receipt   receipt `json:"receipt"`
	Signature []byte  `json:"signature"`
}

func (a Action) valid() bool {
	return validSHA(a.Key) && validSHA(a.Recipe) && a.Target != "" && a.Profile != "" &&
		(a.Kind == "compile" || a.Kind == "archive" || a.Kind == "link")
}

func validObjects(objects []Object, outputs []string) bool {
	if len(objects) == 0 || len(objects) != len(outputs) {
		return false
	}
	var total int64
	for i, o := range objects {
		if o.Name != filepath.Base(outputs[i]) || !filepath.IsLocal(o.Name) ||
			!validSHA(o.Digest) || o.Size < 0 || o.Size > maxBlob || o.Mode&^0777 != 0 {
			return false
		}
		total += o.Size
		if total > maxTotal {
			return false
		}
	}
	return true
}

func (c *Client) authenticate(raw []byte, action Action, outputs []string) ([]Object, bool) {
	var signed envelope
	if json.Unmarshal(raw, &signed) != nil {
		return nil, false
	}
	// Require canonical encoding. No unsigned extension fields, duplicate
	// JSON keys, alternate spellings or trailing bytes are accepted.
	canonical, err := json.Marshal(signed)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, false
	}
	r := signed.Receipt
	message, err := json.Marshal(r)
	if err != nil || !ed25519.Verify(c.public, message, signed.Signature) ||
		r.Format != format || r.Builder != c.builder || r.Toolchain != c.toolchain ||
		r.Action != action || !validObjects(r.Outputs, outputs) {
		return nil, false
	}
	return r.Outputs, true
}

// Fetch installs only verified blobs. The caller publishes a local action
// mapping only after every output and all current inputs have been checked.
func (c *Client) Fetch(ctx context.Context, action Action, outputs []string, localPath func(string) string) ([]Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !action.valid() {
		return nil, errors.New("CONFIG_INVALID: Team 动作参数不完整")
	}
	raw, err := c.readRecord(action.Key)
	if errors.Is(err, os.ErrNotExist) {
		c.misses.Add(1)
		return nil, nil
	}
	if errors.Is(err, errInvalid) {
		return nil, c.reject(action, "签名清单类型或长度异常")
	}
	if err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: 读取 Team 签名清单: %w", err)
	}
	objects, ok := c.authenticate(raw, action, outputs)
	if !ok {
		return nil, c.reject(action, "签名、构建者、工具链、配方或输出不匹配")
	}
	for _, object := range objects {
		var sourceErr error
		err := platform.AtomicWrite(localPath(object.Digest), 0644, func(out io.Writer) error {
			sourceErr = c.readBlob(ctx, object, out)
			return sourceErr
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(sourceErr, os.ErrNotExist) || errors.Is(sourceErr, errInvalid) {
				return nil, c.reject(action, "产物缺失、长度或摘要不匹配")
			}
			return nil, fmt.Errorf("CACHE_FAILED: 导入 Team 产物: %w", err)
		}
	}
	c.hits.Add(1)
	return objects, nil
}

// Publish is called only for actions executed in this invocation. Read the
// certified local bytes again and sign a receipt only after storing all blobs.
func (c *Client) Publish(ctx context.Context, action Action, outputs []string, objects []Object, localPath func(string) string) error {
	if !c.Publishing() {
		return errors.New("CONFIG_INVALID: Team 账户只读")
	}
	if !action.valid() || !validObjects(objects, outputs) {
		return errors.New("CACHE_FAILED: Team 动作或产物超出支持范围")
	}
	r := receipt{format, c.builder, c.toolchain, action, objects}
	message, err := json.Marshal(r)
	if err != nil {
		return err
	}
	for _, object := range objects {
		name := blobPath(object.Digest)
		created, err := c.put(ctx, name, func(out io.Writer) error {
			f, err := os.Open(localPath(object.Digest))
			if err != nil {
				return err
			}
			defer f.Close()
			return copyBlob(ctx, out, f, object)
		})
		if errors.Is(err, errInvalid) {
			return errors.New("INTEGRITY_FAILURE: Team 发布前本机产物发生变化")
		}
		if err != nil {
			return fmt.Errorf("CACHE_FAILED: 发布 Team 产物: %w", err)
		}
		if !created {
			if err = c.readBlob(ctx, object, io.Discard); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return c.reject(action, "已有共享对象与本机产物不一致")
			}
		}
	}
	raw, err := json.Marshal(envelope{r, ed25519.Sign(c.signer, message)})
	if err != nil || len(raw) > maxRecord {
		return errors.New("CACHE_FAILED: Team 签名清单超出上限")
	}
	created, err := c.put(ctx, recordPath(action.Key), func(w io.Writer) error {
		_, err := w.Write(raw)
		return err
	})
	if err != nil {
		return fmt.Errorf("CACHE_FAILED: 发布 Team 签名清单: %w", err)
	}
	if !created {
		other, err := c.readRecord(action.Key)
		if err != nil || !bytes.Equal(raw, other) {
			return c.reject(action, "同一动作已有不同的签名清单")
		}
		return nil
	}
	c.published.Add(1)
	return nil
}
