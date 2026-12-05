package registry

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

const (
	maxSourceArchiveInput   = 2 << 30
	maxSourceArchiveFile    = 1 << 30
	maxSourceArchiveOutput  = 8 << 30
	maxSourceArchiveDecoded = 9 << 30
	maxSourceArchiveEntries = 250000
	maxDecoderWindow        = 64 << 20
	// The XZ decoder also retains index records for blocks within a stream.
	// A tighter compressed-input limit bounds that storage independently of
	// the LZMA2 dictionary and the number of decoded bytes.
	maxSourceXZInput = 128 << 20
)

func sourceArchiveSize(file *os.File) (int64, error) {
	return sourceObjectSize(file, false)
}

func sourceObjectSize(file *os.File, raw bool) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if raw {
		if !info.Mode().IsRegular() || info.Size() > maxSourceArchiveFile {
			return 0, fmt.Errorf("expected a regular source file of at most %d bytes", int64(maxSourceArchiveFile))
		}
	} else if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSourceArchiveInput {
		return 0, fmt.Errorf("expected a regular source archive of 1 to %d bytes", int64(maxSourceArchiveInput))
	}
	return info.Size(), nil
}

func hashSourceArchive(file *os.File) (string, int64, error) {
	return hashSourceObject(file, false)
}

func hashSourceObject(file *os.File, raw bool) (string, int64, error) {
	size, err := sourceObjectSize(file, raw)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.NewSectionReader(file, 0, size+1))
	if err != nil {
		return "", 0, err
	}
	if n != size {
		return "", 0, fmt.Errorf("source object size changed while reading")
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), size, nil
}

func (x *extractor) readCompressedTar(source *io.SectionReader, magic [6]byte) error {
	return x.readArchiveTar(source, magic, false)
}

func (x *extractor) readArchiveTar(source *io.SectionReader, magic [6]byte, plainTar bool) error {
	input := bufio.NewReaderSize(source, 64<<10)
	switch {
	case string(magic[:2]) == "\x1f\x8b":
		reader, err := gzip.NewReader(input)
		if err != nil {
			return err
		}
		defer reader.Close()
		return x.readTar(reader)
	case string(magic[:]) == "\xfd7zXZ\x00":
		if source.Size() > maxSourceXZInput {
			return fmt.Errorf("XZ source archive input exceeds %d bytes", maxSourceXZInput)
		}
		reader, err := (xz.ReaderConfig{DictCap: maxDecoderWindow}).NewReader(input)
		if err != nil {
			return err
		}
		return x.readTar(reader)
	case string(magic[:4]) == "\x28\xb5\x2f\xfd", magic[0]&0xf0 == 0x50 && string(magic[1:4]) == "\x2a\x4d\x18":
		reader, err := zstd.NewReader(input, zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxDecoderWindow), zstd.WithDecoderMaxWindow(maxDecoderWindow),
			zstd.WithDecodeBuffersBelow(0))
		if err != nil {
			return err
		}
		defer reader.Close()
		return x.readTar(reader)
	default:
		if plainTar {
			return x.readTar(input)
		}
		return fmt.Errorf("unsupported source archive format; expected ZIP, tar.gz, tar.xz or tar.zst")
	}
}

type tarStream struct {
	source    io.Reader
	limit     int64
	read      int64
	tailZeros int64
	terminal  error
}

func (r *tarStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	remaining := r.limit - r.read
	if remaining == 0 {
		var extra [1]byte
		n, err := r.source.Read(extra[:])
		if n != 0 {
			err = fmt.Errorf("decoded tar stream exceeds %d bytes", r.limit)
		}
		r.terminal = err
		return 0, err
	}
	p = p[:min(int64(len(p)), remaining)]
	n, err := r.source.Read(p)
	r.terminal = err
	r.read += int64(n)
	end := n
	for end > 0 && p[end-1] == 0 {
		end--
	}
	if end != 0 {
		r.tailZeros = 0
	}
	r.tailZeros += int64(n - end)
	return n, err
}

// Tar writers may pad a complete archive with zeros. Consume that padding and
// the compressor trailer, rejecting concatenated tar payloads and bad checksums.
func (r *tarStream) checkPadding() error {
	var block [32 << 10]byte
	for {
		n, err := r.Read(block[:])
		if int64(n) > r.tailZeros {
			return fmt.Errorf("nonzero data after tar end marker")
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
