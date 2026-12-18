package registry

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// 按 ZIP 与 ZIP64 规范的固定尾部尺寸定位中央目录，同时为可变长度的归档注释预留空间。
const (
	zipEndSize    = 22
	zip64EndSize  = 56
	zip64Locator  = 20
	zipMaxComment = 65535
)

// openMirrorIndex 在调用标准 ZIP 读取器之前先核对索引规模和位置，
// 避免按尚未验证的归档声明分配内存。
func openMirrorIndex(input io.ReaderAt, size int64) (*zip.Reader, error) {
	if err := checkMirrorIndex(input, size); err != nil {
		return nil, err
	}
	return zip.NewReader(input, size)
}

// checkMirrorIndex archive/zip 可能在读取首个中央目录成员之前按 ZIP64 条目数预分配内存。
// 先检查数量和目录大小，底层 ReaderAt 的实际读取预算仍独立生效。
func checkMirrorIndex(input io.ReaderAt, size int64) error {
	tailStart := max(int64(0), size-zipEndSize-zipMaxComment)
	tail := make([]byte, size-tailStart)
	if _, err := input.ReadAt(tail, tailStart); err != nil {
		return err
	}
	var end []byte
	var endOffset int64
	// 从末尾反向查找结束记录，并要求声明的注释长度恰好覆盖剩余字节，
	// 避免误用注释中的相同字节序列。
	for i := len(tail) - zipEndSize; i >= 0; i-- {
		if string(tail[i:i+4]) == "PK\x05\x06" &&
			int(binary.LittleEndian.Uint16(tail[i+20:])) == len(tail)-i-zipEndSize {
			end, endOffset = tail[i:], tailStart+int64(i)
			break
		}
	}
	if end == nil {
		return zip.ErrFormat
	}
	if binary.LittleEndian.Uint32(end[4:8]) != 0 {
		return fmt.Errorf("multiple-disk registry ZIPs are unsupported")
	}
	localRecords := uint64(binary.LittleEndian.Uint16(end[8:]))
	records := uint64(binary.LittleEndian.Uint16(end[10:]))
	directorySize := uint64(binary.LittleEndian.Uint32(end[12:]))
	directoryOffset := uint64(binary.LittleEndian.Uint32(end[16:]))
	endOfDirectory := uint64(endOffset)
	// 普通字段达到哨兵值时检查 ZIP64 定位记录，确认偏移有界且属于单卷后才读取宽字段。
	if (records == 0xffff || directorySize == 0xffffffff || directoryOffset == 0xffffffff) && endOffset >= zip64Locator {
		var locator [zip64Locator]byte
		if _, err := input.ReadAt(locator[:], endOffset-zip64Locator); err != nil {
			return err
		}
		if bytes.HasPrefix(locator[:], []byte("PK\x06\x07")) {
			offset := binary.LittleEndian.Uint64(locator[8:])
			if binary.LittleEndian.Uint32(locator[4:]) != 0 || binary.LittleEndian.Uint32(locator[16:]) != 1 ||
				endOffset < zip64Locator+zip64EndSize || offset > uint64(endOffset-zip64Locator-zip64EndSize) {
				return zip.ErrFormat
			}
			var wide [zip64EndSize]byte
			if _, err := input.ReadAt(wide[:], int64(offset)); err != nil {
				return err
			}
			if !bytes.HasPrefix(wide[:], []byte("PK\x06\x06")) || binary.LittleEndian.Uint64(wide[4:]) < zip64EndSize-12 || binary.LittleEndian.Uint64(wide[16:24]) != 0 {
				return zip.ErrFormat
			}
			localRecords = binary.LittleEndian.Uint64(wide[24:])
			records = binary.LittleEndian.Uint64(wide[32:])
			directorySize = binary.LittleEndian.Uint64(wide[40:])
			directoryOffset = binary.LittleEndian.Uint64(wide[48:])
			endOfDirectory = offset
		}
	}
	if records != localRecords {
		return fmt.Errorf("multiple-disk registry ZIPs are unsupported")
	}
	if records > mirrorZIPMaxEntries || directorySize > mirrorZIPMaxIndex {
		return fmt.Errorf("registry ZIP central directory exceeds its entry or byte limit")
	}
	// 先检查起点再用减法比较剩余空间，避免不可信的偏移和长度相加溢出。
	if directoryOffset > endOfDirectory || directorySize > endOfDirectory-directoryOffset {
		return io.ErrUnexpectedEOF
	}
	return nil
}
