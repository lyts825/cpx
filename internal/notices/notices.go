// Package notices provides the bundled third-party notices for the Go executable.
package notices

import (
	_ "embed"
	"io"
)

//go:embed THIRD_PARTY.txt
var thirdParty string

// Write writes the notices included in the executable to w.
func Write(w io.Writer) error {
	_, err := io.WriteString(w, thirdParty)
	return err
}
