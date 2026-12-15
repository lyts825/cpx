package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"cpx/internal/build"
	"cpx/internal/resolve"
	"cpx/internal/teamcache"
	"cpx/internal/toolchain"
)

func writeJSON(out io.Writer, value any) error {
	return json.NewEncoder(out).Encode(value)
}

type buildResult struct {
	SharedCache     *teamcache.Stats      `json:"shared_cache,omitempty"`
	Timings         map[string]float64    `json:"timings_ms,omitempty"`
	Compiler        *toolchain.Candidate  `json:"compiler,omitempty"`
	ToolchainDigest string                `json:"toolchain_digest,omitempty"`
	Compatibility   []compatibilityRecord `json:"compatibility,omitempty"`
	Command         string                `json:"command"`
	Mode            string                `json:"mode"`
	Target          string                `json:"target,omitempty"`
	Profile         string                `json:"profile,omitempty"`
	Path            string                `json:"path,omitempty"`
	Message         string                `json:"message,omitempty"`
	DurationMs      int64                 `json:"duration_ms,omitempty"`
	Products        []buildProductResult  `json:"products"`
}

type buildProductResult struct {
	Package string `json:"package"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
}

type dependencyResult struct {
	Command       string                   `json:"command"`
	Path          string                   `json:"path"`
	TotalPackages int                      `json:"total_packages,omitempty"`
	Added         []resolve.PackageSummary `json:"added,omitempty"`
	Removed       []resolve.PackageSummary `json:"removed,omitempty"`
	Updated       []resolve.PackageUpdate  `json:"updated,omitempty"`
	LockChanged   bool                     `json:"lock_changed,omitempty"`
	DryRun        bool                     `json:"dry_run,omitempty"`
	DurationMs    int64                    `json:"duration_ms,omitempty"`
}

func writeDependencyResult(out, errOut io.Writer, o options, command, path string, report resolve.ResolutionReport, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       command,
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, false)
	}
	return nil
}

func writeLockResult(out, errOut io.Writer, o options, path string, report resolve.ResolutionReport, checkOnly bool, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       "lock",
			DryRun:        o.values["dry-run"] != "",
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, checkOnly)
		if o.values["dry-run"] != "" {
			if report.LockChanged {
				fmt.Fprintln(errOut, "预演发现锁文件变更，未写入 cpx.lock")
			} else {
				fmt.Fprintln(errOut, "预演未发现锁文件变更")
			}
		}
	}
	return nil
}

func newCommandResult(command, mode, target, profile string) buildResult {
	if mode == "" {
		mode = command
	}
	return buildResult{Command: command, Mode: mode, Target: target, Profile: profile, Products: []buildProductResult{}}
}

func productResult(p build.Product, path string) buildProductResult {
	return buildProductResult{Package: p.Package, Name: p.Name, Kind: p.Kind, Path: path}
}
