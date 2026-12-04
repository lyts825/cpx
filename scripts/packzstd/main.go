// Command packzstd encodes release payloads during packaging.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if err := encode(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func encode(args []string) error {
	if len(args) != 1 || args[0] != "payload" && args[0] != "tree" {
		return errors.New("expected one encoding profile: payload or tree")
	}
	level, window := zstd.SpeedBestCompression, 128<<20
	if args[0] == "tree" {
		level, window = zstd.SpeedBetterCompression, 1<<20
	}
	writer, err := zstd.NewWriter(os.Stdout, zstd.WithEncoderLevel(level),
		zstd.WithWindowSize(window), zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(true))
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(writer, os.Stdin, make([]byte, 1<<20))
	return errors.Join(copyErr, writer.Close())
}
