// Command releaseauth 使用受信任的源码版本签署或验证发行清单。
package main

import (
	"flag"
	"fmt"
	"os"

	"kaede/internal/registry"
	"kaede/internal/version"
)

// main 按子命令区分密钥来源。签名读取外部私钥文件，验签要求调用方独立提供公钥，
// 指定单个文件时仍需验证清单签名。
func main() {
	if len(os.Args) < 2 {
		usage()
	}
	flags := flag.NewFlagSet("releaseauth "+os.Args[1], flag.ExitOnError)
	dir := flags.String("dir", "", "directory containing SHA256SUMS")
	var key, file string
	switch os.Args[1] {
	case "sign":
		flags.StringVar(&key, "sign-key", "", "external Ed25519 PKCS#8 PEM file")
	case "verify":
		flags.StringVar(&key, "public-key", "", "independently trusted raw Ed25519 public key in base64")
		flags.StringVar(&file, "file", "", "verify only this asset and the signed manifest")
	default:
		usage()
	}
	flags.Parse(os.Args[2:])
	if flags.NArg() != 0 || *dir == "" || key == "" {
		usage()
	}
	var id string
	var err error
	if os.Args[1] == "sign" {
		id, err = registry.SignRelease(*dir, key)
	} else {
		id, err = registry.VerifyRelease(*dir, key, file)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "releaseauth:", err)
		os.Exit(1)
	}
	fmt.Printf("%s OK  cpx %s  key %s\n", os.Args[1], version.String(), id)
}

// usage 以参数错误码退出，便于打包脚本区分调用错误和签名验证失败。
func usage() {
	fmt.Fprintln(os.Stderr, "releaseauth sign --dir DIR --sign-key PEM\nreleaseauth verify --dir DIR --public-key BASE64 [--file NAME]")
	os.Exit(2)
}
