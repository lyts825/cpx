package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"cpx/internal/resolve"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

type terminalUI struct {
	w     io.Writer
	color bool
	tty   bool
}

func newTerminalUI(w io.Writer, colorMode string) terminalUI {
	tty := isTerminalWriter(w)
	color := shouldUseColor(colorMode, tty, w)
	return terminalUI{w: w, color: color, tty: tty}
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isConsole(f)
}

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

func (u terminalUI) style(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return code + s + ansiReset
}

func (u terminalUI) bold(s string) string   { return u.style(ansiBold, s) }
func (u terminalUI) dim(s string) string    { return u.style(ansiDim, s) }
func (u terminalUI) green(s string) string  { return u.style(ansiGreen, s) }
func (u terminalUI) red(s string) string    { return u.style(ansiRed, s) }
func (u terminalUI) yellow(s string) string { return u.style(ansiYellow, s) }
func (u terminalUI) cyan(s string) string   { return u.style(ansiCyan, s) }
func (u terminalUI) boldRed(s string) string {
	return u.style(ansiBold+ansiRed, s)
}
func (u terminalUI) boldCyan(s string) string {
	return u.style(ansiBold+ansiCyan, s)
}
func (u terminalUI) boldGreen(s string) string {
	return u.style(ansiBold+ansiGreen, s)
}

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

func (u terminalUI) clearStatusLine() {
	if u.w == nil || !u.tty {
		return
	}
	fmt.Fprint(u.w, "\r\x1b[2K")
}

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

func formatPackageVersion(version string, revision int) string {
	if revision > 1 {
		return fmt.Sprintf("%s#%d", version, revision)
	}
	return version
}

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

// FormatDiagnostic renders a uv-style human-readable error and optional hint.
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
