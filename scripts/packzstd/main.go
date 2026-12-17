// Command packzstd 在打包时从标准输入读取发行数据，将 zstd 字节流写到标准输出。
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// main 将错误发往标准错误，避免诊断文字混入压缩包。
func main() {
	if err := encode(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// encode 为工具链载荷和目录清单选择不同的窗口。清单使用较小窗口，
// 读取清单时无需为整套工具链预留同等解压资源。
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
	// 关闭编码器时还要写出末尾数据和校验值，输入复制和收尾的错误都需要保留。
	return errors.Join(copyErr, writer.Close())
}
