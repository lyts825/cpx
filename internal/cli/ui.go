package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"kaede/internal/resolve"
)

// ANSI 样式可以组合使用，输出每个字段后由 style 统一复位，避免影响终端后续显示。
const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

// terminalUI 记录目标输出流是否连接终端以及是否启用颜色。两者分开判断，
// 强制着色不会把管道变成能刷新的终端。
type terminalUI struct {
	w     io.Writer
	color bool
	tty   bool
}

// newTerminalUI 针对实际写入的流探测终端能力，
// 允许普通结果与错误输出分别采用合适的显示方式。
func newTerminalUI(w io.Writer, colorMode string) terminalUI {
	tty := isTerminalWriter(w)
	color := shouldUseColor(colorMode, tty, w)
	return terminalUI{w: w, color: color, tty: tty}
}

// isTerminalWriter 仅对实际文件句柄调用平台探测，
// 内存缓冲区等普通 Writer 不使用原地刷新的终端控制序列。
func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isConsole(f)
}

// shouldUseColor 显式颜色选项优先。
// 自动模式依次考虑禁用颜色的环境设置、强制着色请求和当前终端的控制序列支持。
func shouldUseColor(mode string, tty bool, w io.Writer) bool {
	switch mode {
	case "always":
		if f, ok := w.(*os.File); ok && tty {
			_ = enableVirtualTerminal(f)
		}
		return true
	case "never":
		return false
	default:
		if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
			return false
		}
		if force := os.Getenv("CLICOLOR_FORCE"); force != "" && force != "0" {
			if f, ok := w.(*os.File); ok && tty {
				_ = enableVirtualTerminal(f)
			}
			return true
		}
		if !tty {
			return false
		}
		if f, ok := w.(*os.File); ok {
			return enableVirtualTerminal(f)
		}
		return true
	}
}

// style 只为非空文本包裹样式并在末尾恢复默认属性，防止相邻字段继承前一段颜色。
func (u terminalUI) style(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return code + s + ansiReset
}

// bold 突出帮助标题和包名，纯文本模式下保留原文。
func (u terminalUI) bold(s string) string { return u.style(ansiBold, s) }

// dim 弱化耗时、版本和进度编号等辅助信息。
func (u terminalUI) dim(s string) string { return u.style(ansiDim, s) }

// green 为依赖变更中的新增标记着色。
func (u terminalUI) green(s string) string { return u.style(ansiGreen, s) }

// red 标记移除项等需要提醒读者的内容。
func (u terminalUI) red(s string) string { return u.style(ansiRed, s) }

// yellow 为版本变更标记提供与新增和移除不同的颜色。
func (u terminalUI) yellow(s string) string { return u.style(ansiYellow, s) }

// cyan 在帮助列表中突出可输入的命令名称。
func (u terminalUI) cyan(s string) string { return u.style(ansiCyan, s) }

// boldRed 强调错误标签，将正文保留为常规样式。
func (u terminalUI) boldRed(s string) string {
	return u.style(ansiBold+ansiRed, s)
}

// boldCyan 强调可执行的操作提示，便于与前面的诊断正文区分。
func (u terminalUI) boldCyan(s string) string {
	return u.style(ansiBold+ansiCyan, s)
}

// boldGreen 为成功状态提供加粗的绿色标签。
func (u terminalUI) boldGreen(s string) string {
	return u.style(ansiBold+ansiGreen, s)
}

// statusLine 在交互终端覆盖当前行。输出被重定向时按行追加，以便保留完整的日志记录。
func (u terminalUI) statusLine(text string) {
	if u.w == nil {
		return
	}
	if u.tty {
		fmt.Fprintf(u.w, "\r\x1b[2K%s", text)
		return
	}
	fmt.Fprintln(u.w, text)
}

// clearStatusLine 仅在交互终端清除动态状态行，避免在日志文件中留下光标控制字符。
func (u terminalUI) clearStatusLine() {
	if u.w == nil || !u.tty {
		return
	}
	fmt.Fprint(u.w, "\r\x1b[2K")
}

// formatDuration 将耗时按毫秒或秒显示，不足一毫秒时保留量级提示，避免显示成零。
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Millisecond {
		return "<1ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

// formatBytes 将字节数按二进制单位缩放，负值按零显示，未知总量由调用方决定是否省略。
func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// formatPackageVersion 仅在修订号大于一时加上 #修订号，保持首次发布的版本显示简洁。
func formatPackageVersion(version string, revision int) string {
	if revision > 1 {
		return fmt.Sprintf("%s#%d", version, revision)
	}
	return version
}

// writeResolutionSummary 根据检查模式和锁复用情况输出解析摘要，
// 随后按新增、更新和移除分组展示包版本差异。
func writeResolutionSummary(w io.Writer, colorMode string, report resolve.ResolutionReport, checkOnly bool) {
	if w == nil {
		return
	}
	ui := newTerminalUI(w, colorMode)
	elapsed := ui.dim(formatDuration(report.Duration))
	switch {
	case checkOnly:
		fmt.Fprintf(w, "锁文件已是最新（%d 个包），耗时 %s\n", report.TotalPackages, elapsed)
	case report.ReusedLock && len(report.Added) == 0 && len(report.Removed) == 0 && len(report.Updated) == 0:
		fmt.Fprintf(w, "锁文件已是最新（%d 个包），耗时 %s\n", report.TotalPackages, elapsed)
	default:
		fmt.Fprintf(w, "已解析 %d 个包，耗时 %s\n", report.TotalPackages, elapsed)
	}
	for _, pkg := range report.Added {
		fmt.Fprintf(w, " %s %s %s\n", ui.green("+"), ui.bold(pkg.Name), ui.dim(formatPackageVersion(pkg.Version, pkg.Revision)))
	}
	for _, pkg := range report.Updated {
		oldVer := formatPackageVersion(pkg.OldVersion, pkg.OldRevision)
		newVer := formatPackageVersion(pkg.NewVersion, pkg.NewRevision)
		fmt.Fprintf(w, " %s %s %s\n", ui.yellow("~"), ui.bold(pkg.Name), ui.dim(oldVer+" -> "+newVer))
	}
	for _, pkg := range report.Removed {
		fmt.Fprintf(w, " %s %s %s\n", ui.red("-"), ui.bold(pkg.Name), ui.dim(formatPackageVersion(pkg.Version, pkg.Revision)))
	}
}

// FormatDiagnostic 将错误渲染为带诊断码的终端消息。去掉正文已有的同名代码前缀，
// 没有细节时使用分类摘要，最后单独展示修复建议。
func FormatDiagnostic(w io.Writer, err error, colorMode string) {
	if err == nil || w == nil {
		return
	}
	code, _ := Classify(err)
	ui := newTerminalUI(w, colorMode)
	detail := strings.TrimSpace(strings.TrimPrefix(err.Error(), code+": "))
	summary := DiagnosticSummary(code)
	label := ui.boldRed("error") + ui.dim("["+code+"]") + ui.boldRed(":")
	if detail == "" {
		fmt.Fprintf(w, "%s %s\n", label, summary)
	} else {
		fmt.Fprintf(w, "%s %s\n", label, detail)
	}
	if hint := ExtractHint(err, code); hint != "" {
		fmt.Fprintf(w, "  %s %s\n", ui.boldCyan("hint:"), hint)
	}
}
