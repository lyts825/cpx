package registry

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

const (
	zipEndSize    = 22
	zip64EndSize  = 56
	zip64Locator  = 20
	zipMaxComment = 65535
)

func openMirrorIndex(input io.ReaderAt, size int64) (*zip.Reader, error) {
	if err := checkMirrorIndex(input, size); err != nil {
		return nil, err
	}
	return zip.NewReader(input, size)
}

// Archive/zip may preallocate from the ZIP64 entry count before reading the
// first central-directory member. Validate that count and the directory size
// before calling it, in addition to budgeting the actual ReaderAt requests.
func checkMirrorIndex(input io.ReaderAt, size int64) error {
	tailStart := max(int64(0), size-zipEndSize-zipMaxComment)
	tail := make([]byte, size-tailStart)
	if _, err := input.ReadAt(tail, tailStart); err != nil {
		return err
	}
	var end []byte
	var endOffset int64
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
	if directoryOffset > endOfDirectory || directorySize > endOfDirectory-directoryOffset {
		return io.ErrUnexpectedEOF
	}
	return nil
}
