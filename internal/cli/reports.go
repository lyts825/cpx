package cli

import (
	"encoding/json"
	"io"

	"cpx/internal/build"
)

func writeJSON(out io.Writer, value any) error {
	return json.NewEncoder(out).Encode(value)
}

type buildResult struct {
	Command  string               `json:"command"`
	Mode     string               `json:"mode"`
	Target   string               `json:"target,omitempty"`
	Profile  string               `json:"profile,omitempty"`
	Path     string               `json:"path,omitempty"`
	Message  string               `json:"message,omitempty"`
	Products []buildProductResult `json:"products"`
}

type buildProductResult struct {
	Package string `json:"package"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
}

type dependencyResult struct {
	Command string `json:"command"`
	Path    string `json:"path"`
}

func writeDependencyResult(out io.Writer, o options, command, path string, err error) error {
	if err == nil && o.values["json"] != "" {
		return writeJSON(out, dependencyResult{Command: command, Path: path})
	}
	return writeResult(out, path, err)
}

func writeBuildPath(out io.Writer, o options, mode, path string, err error) error {
	if err == nil && o.values["json"] != "" {
		report := newBuildResult(mode, "", "")
		report.Path = path
		return writeJSON(out, report)
	}
	return writeResult(out, path, err)
}

func newBuildResult(mode, target, profile string) buildResult {
	if mode == "" {
		mode = "build"
	}
	return buildResult{Command: "build", Mode: mode, Target: target, Profile: profile, Products: []buildProductResult{}}
}

func productResult(p build.Product, path string) buildProductResult {
	return buildProductResult{Package: p.Package, Name: p.Name, Kind: p.Kind, Path: path}
}
