// Package version holds the software version used in all platform builds.
package version

import (
	_ "embed"
	"strings"
)

// Edition keeps per-user build services separate across release lines.
const Edition = "personal"

//go:embed VERSION
var release string

func String() string { return strings.TrimSpace(release) }
