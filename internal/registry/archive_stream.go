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

// 分开限制归档输入、单个成员、展开文件总量、解码流、条目数与解码窗口。
// 解码预算还包括 TAR 元数据和填充。
const (
	maxSourceArchiveInput   = 2 << 30
	maxSourceArchiveFile    = 1 << 30
	maxSourceArchiveOutput  = 8 << 30
	maxSourceArchiveDecoded = 9 << 30
	maxSourceArchiveEntries = 250000
	maxDecoderWindow        = 64 << 20
	// XZ 解码器还会保留流内各块的索引记录。额外收紧压缩输入大小，独立限制这部分存储，
	// 不能只依赖 LZMA2 字典和解码字节上限。
	maxSourceXZInput = 128 << 20
)

// sourceArchiveSize 检查源码归档的常规文件类型和允许的非空长度。
func sourceArchiveSize(file *os.File) (int64, error) {
	return sourceObjectSize(file, false)
}

// sourceObjectSize 归档必须非空，逐文件来源允许空文件并使用单个源码文件的大小上限。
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

// hashSourceArchive 在归档大小限制内计算原始传输字节的摘要，
// 同时返回后续解码应使用的文件长度。
func hashSourceArchive(file *os.File) (string, int64, error) {
	return hashSourceObject(file, false)
}

// hashSourceObject 使用独立区段从文件开头计算摘要，保留原文件游标。额外探测一个字节，
// 以发现统计大小后内容增长或截短。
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

// readCompressedTar 根据文件头选择支持的压缩格式，未显式允许时不尝试直接解析裸 TAR。
func (x *extractor) readCompressedTar(source *io.SectionReader, magic [6]byte) error {
	return x.readArchiveTar(source, magic, false)
}

// readArchiveTar 识别 gzip、XZ 和 Zstandard，并限制解码器的内存使用。
// 只有调用方显式允许时才把未识别的输入作为未压缩 TAR 读取。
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

// tarStream 统计已解码的 TAR 字节总数及结尾连续零字节数，并保留底层的终止错误供后续检查。
type tarStream struct {
	source    io.Reader
	limit     int64
	read      int64
	tailZeros int64
	terminal  error
}

// Read 将单次读取限制在剩余额度内，额度耗尽后探测真实结尾。跨读取累计尾部零字节，
// 使跨块的结束标记仍能被识别。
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

// checkPadding 继续消费 TAR 终止符后的补零与压缩流尾部，拒绝额外非零载荷，
// 并把解压器的校验和错误传回调用方。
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
