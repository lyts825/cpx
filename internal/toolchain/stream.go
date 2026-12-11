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

const maxZstdWindow = 128 << 20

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

// The producer emits a single data frame. Walk the block headers without
// decoding them so empty, skippable, or concatenated trailers are also rejected.
func checkFrameEnd(data string, header zstd.Header) error {
	remaining := data[header.HeaderSize:]
	for {
		if len(remaining) < 3 {
			return io.ErrUnexpectedEOF
		}
		field := uint32(remaining[0]) | uint32(remaining[1])<<8 | uint32(remaining[2])<<16
		size := int(field >> 3)
		if size > 128<<10 {
			return fmt.Errorf("oversized block in embedded Zstandard stream")
		}
		switch (field >> 1) & 3 {
		case 1: // RLE stores one byte regardless of its decoded length.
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

type boundedStream struct {
	ctx    context.Context
	source io.Reader
	limit  int64
	size   int64
	err    error
}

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
