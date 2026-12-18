package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// maxZstdWindow 限制解码器的滑动窗口，独立于整个解压结果的字节预算。
const maxZstdWindow = 128 << 20

// authenticate 先排除空数据和过大的归档，再分段计算 SHA-256。
// 复用小缓冲区以免复制完整内嵌字符串，分段之间可响应取消。
func authenticate(ctx context.Context, data, digest, label string, limit int) error {
	if len(data) == 0 || len(data) > limit {
		return fmt.Errorf("invalid embedded toolchain %s size", label)
	}
	hash := sha256.New()
	buffer := make([]byte, 256<<10)
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := copy(buffer, data)
		_, _ = hash.Write(buffer[:n])
		data = data[n:]
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return fmt.Errorf("embedded toolchain %s SHA-256 does not match the release", label)
	}
	return nil
}

// openZstd 检查帧类型、字典、窗口和已声明的展开长度，再按受限内存与并行度创建解码器。
// 实际解压总量由 boundedStream 计量。
func openZstd(data string, limit uint64, workers int) (*zstd.Decoder, error) {
	var header zstd.Header
	if err := header.Decode([]byte(data[:min(len(data), zstd.HeaderMaxSize)])); err != nil {
		return nil, fmt.Errorf("invalid embedded Zstandard stream: %w", err)
	}
	if header.Skippable || header.DictionaryID != 0 || header.WindowSize > maxZstdWindow ||
		header.SingleSegment && header.FrameContentSize > maxZstdWindow ||
		header.HasFCS && header.FrameContentSize > limit {
		return nil, fmt.Errorf("embedded Zstandard stream exceeds the supported frame limits")
	}
	if err := checkFrameEnd(data, header); err != nil {
		return nil, err
	}
	return zstd.NewReader(strings.NewReader(data), zstd.WithDecoderConcurrency(workers),
		zstd.WithDecoderMaxMemory(maxZstdWindow), zstd.WithDecoderMaxWindow(maxZstdWindow),
		zstd.WithDecodeBuffersBelow(0))
}

// checkFrameEnd 发布端只生成一个数据帧。无需解压即可沿块头找到末尾，
// 拒绝额外的空帧、可跳过帧或拼接数据。
func checkFrameEnd(data string, header zstd.Header) error {
	remaining := data[header.HeaderSize:]
	for {
		if len(remaining) < 3 {
			return io.ErrUnexpectedEOF
		}
		// 三字节小端块头的低三位分别编码结束标志和块类型，其余位给出大小。
		field := uint32(remaining[0]) | uint32(remaining[1])<<8 | uint32(remaining[2])<<16
		size := int(field >> 3)
		if size > 128<<10 {
			return fmt.Errorf("oversized block in embedded Zstandard stream")
		}
		switch (field >> 1) & 3 {
		case 1: // RLE 块无论展开多长都只存一个字节。
			size = 1
		case 3:
			return fmt.Errorf("invalid block in embedded Zstandard stream")
		}
		if len(remaining)-3 < size {
			return io.ErrUnexpectedEOF
		}
		remaining = remaining[3+size:]
		if field&1 == 1 {
			break
		}
	}
	trailer := 0
	if header.HasCheckSum {
		trailer = 4
	}
	if len(remaining) != trailer {
		return fmt.Errorf("incorrect trailer length for embedded Zstandard stream")
	}
	return nil
}

// boundedStream 在解压器或文件读取器外累计已读字节并保留终止错误，
// 供上层核实数据是否完整结束。
type boundedStream struct {
	ctx    context.Context
	source io.Reader
	limit  int64
	size   int64
	err    error
}

// Read 只向调用方交付预算内的内容。恰好用尽预算时再探测一个字节，区分正常结束与超量数据。
func (stream *boundedStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if stream.err != nil {
		return 0, stream.err
	}
	if err := stream.ctx.Err(); err != nil {
		return 0, err
	}
	if stream.size == stream.limit {
		var extra [1]byte
		n, err := stream.source.Read(extra[:])
		if n > 0 {
			err = fmt.Errorf("embedded toolchain stream exceeds %d decoded bytes", stream.limit)
		}
		stream.err = err
		return 0, err
	}
	n, err := stream.source.Read(p[:min(int64(len(p)), stream.limit-stream.size)])
	stream.size += int64(n)
	stream.err = err
	return n, err
}
