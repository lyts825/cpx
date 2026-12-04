package registry

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

const (
	maxPatchedFileBytes = 64 << 20
	maxHunkRows         = 1_000_000
	noNewlineMarker     = "\\ No newline at end of file"
)

type fileDiff struct {
	name       string
	add        bool
	remove     bool
	executable bool
	gitMode    string
	hunks      []diffHunk
}

type diffHunk struct {
	oldLine, newLine int
	rows             []diffRow
}

type diffRow struct {
	kind byte
	text []byte
}

type patchParser struct {
	rest []byte
	line int
	rows int
}

func (p *patchParser) peek() []byte {
	if end := bytes.IndexByte(p.rest, '\n'); end >= 0 {
		return p.rest[:end+1]
	}
	return p.rest
}

func (p *patchParser) take() ([]byte, error) {
	line := p.peek()
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return nil, fmt.Errorf("unterminated patch line %d", p.line+1)
	}
	p.rest = p.rest[len(line):]
	p.line++
	return line, nil
}

func patchMetadata(line []byte) string {
	return string(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'}))
}

func (p *patchParser) header(prefix string) (string, error) {
	line, err := p.take()
	if err != nil {
		return "", err
	}
	value, ok := strings.CutPrefix(patchMetadata(line), prefix)
	if !ok || value == "" || strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("expected %q header at patch line %d", prefix, p.line)
	}
	name, _, _ := strings.Cut(value, "\t")
	return name, nil
}

func (p *patchParser) nextFile() (fileDiff, error) {
	var result fileDiff
	var gitHeader, gitChange string
	if strings.HasPrefix(patchMetadata(p.peek()), "diff --git ") {
		line, err := p.take()
		if err != nil {
			return result, err
		}
		gitHeader = strings.TrimPrefix(patchMetadata(line), "diff --git ")
		if gitHeader == "" {
			return result, fmt.Errorf("empty Git member header")
		}
		for !bytes.HasPrefix(p.peek(), []byte("--- ")) && len(p.rest) != 0 {
			line, err = p.take()
			if err != nil {
				return result, err
			}
			text := patchMetadata(line)
			switch {
			case strings.HasPrefix(text, "index ") && result.gitMode == "":
				parts := strings.Fields(text)
				if len(parts) < 2 || len(parts) > 3 || !validGitIndex(parts[1]) {
					return result, fmt.Errorf("invalid Git index at patch line %d", p.line)
				}
				if len(parts) == 3 {
					result.gitMode = parts[2]
				} else {
					result.gitMode = "index"
				}
			case strings.HasPrefix(text, "new file mode ") && gitChange == "":
				gitChange = "new"
				mode := strings.TrimPrefix(text, "new file mode ")
				if !regularGitMode(mode) {
					return result, fmt.Errorf("unsupported Git file type %q", mode)
				}
				result.executable = mode == "100755"
			case strings.HasPrefix(text, "deleted file mode ") && gitChange == "":
				gitChange = "deleted"
				mode := strings.TrimPrefix(text, "deleted file mode ")
				if !regularGitMode(mode) {
					return result, fmt.Errorf("unsupported Git file type %q", mode)
				}
				result.executable = mode == "100755"
			default:
				return result, fmt.Errorf("unsupported Git patch metadata at line %d", p.line)
			}
		}
	}
	oldPath, err := p.header("--- ")
	if err != nil {
		return result, err
	}
	newPath, err := p.header("+++ ")
	if err != nil {
		return result, err
	}
	result.add, result.remove = oldPath == "/dev/null", newPath == "/dev/null"
	if result.add && result.remove {
		return result, fmt.Errorf("both patch paths are /dev/null")
	}
	if old, oldPrefix := strings.CutPrefix(oldPath, "a/"); oldPrefix || result.add {
		if next, newPrefix := strings.CutPrefix(newPath, "b/"); newPrefix || result.remove {
			if oldPrefix {
				oldPath = old
			}
			if newPrefix {
				newPath = next
			}
		}
	}
	result.name = newPath
	if result.remove {
		result.name = oldPath
	}
	if !result.add && !result.remove && oldPath != newPath {
		return result, fmt.Errorf("patch changes file path from %q to %q", oldPath, newPath)
	}
	if !portablePatchPath(result.name) {
		return result, fmt.Errorf("unsafe patch path %q", result.name)
	}
	if gitHeader != "" && gitHeader != "a/"+result.name+" b/"+result.name {
		return result, fmt.Errorf("Git patch path does not match %q", result.name)
	}
	if gitChange == "new" && !result.add || gitChange == "deleted" && !result.remove {
		return result, fmt.Errorf("Git patch mode contradicts file headers for %q", result.name)
	}
	if result.gitMode == "index" {
		result.gitMode = ""
	}
	if result.gitMode != "" && !regularGitMode(result.gitMode) {
		return result, fmt.Errorf("unsupported Git file type %q", result.gitMode)
	}
	for bytes.HasPrefix(p.peek(), []byte("@@ ")) {
		hunk, err := p.hunk(result.add || result.remove)
		if err != nil {
			return result, err
		}
		result.hunks = append(result.hunks, hunk)
	}
	if len(result.hunks) == 0 {
		return result, fmt.Errorf("missing unified diff hunk for %q", result.name)
	}
	if gitChange == "deleted" {
		mode := "100644"
		if result.executable {
			mode = "100755"
		}
		if result.gitMode != "" && result.gitMode != mode {
			return result, fmt.Errorf("contradictory Git modes for %q", result.name)
		}
		result.gitMode = mode
	}
	if gitChange == "new" && result.gitMode != "" && result.executable != (result.gitMode == "100755") {
		return result, fmt.Errorf("contradictory Git modes for %q", result.name)
	}
	return result, nil
}

func portablePatchPath(name string) bool {
	return len(name) <= 1024 && strings.Count(name, "/") < 64 && portablePath(name)
}

func regularGitMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

func validGitIndex(value string) bool {
	old, next, ok := strings.Cut(value, "..")
	return ok && len(old) >= 4 && len(old) <= 64 && len(next) >= 4 && len(next) <= 64 &&
		strings.Trim(old+next, "0123456789abcdef") == ""
}

func (p *patchParser) hunk(creatingOrDeleting bool) (diffHunk, error) {
	var hunk diffHunk
	line, err := p.take()
	if err != nil {
		return hunk, err
	}
	header := strings.TrimPrefix(patchMetadata(line), "@@ -")
	oldText, more, ok := strings.Cut(header, " +")
	newText, tail, closed := strings.Cut(more, " @@")
	oldLine, oldCount, oldOK := diffRange(oldText)
	newLine, newCount, newOK := diffRange(newText)
	if !bytes.HasPrefix(line, []byte("@@ -")) || !ok || !closed || !oldOK || !newOK ||
		tail != "" && !strings.HasPrefix(tail, " ") || strings.IndexByte(tail, 0) >= 0 {
		return hunk, fmt.Errorf("invalid unified diff hunk header at line %d", p.line)
	}
	hunk.oldLine, hunk.newLine = oldLine, newLine
	var oldUsed, newUsed int
	changed := false
	for oldUsed < oldCount || newUsed < newCount {
		if p.rows >= maxHunkRows {
			return hunk, fmt.Errorf("too many unified diff lines")
		}
		p.rows++
		line, err := p.take()
		if err != nil {
			return hunk, err
		}
		kind := line[0]
		switch kind {
		case ' ':
			oldUsed++
			newUsed++
		case '+':
			newUsed++
			changed = true
		case '-':
			oldUsed++
			changed = true
		default:
			return hunk, fmt.Errorf("invalid unified diff row at line %d", p.line)
		}
		if oldUsed > oldCount || newUsed > newCount || bytes.IndexByte(line[1:], 0) >= 0 {
			return hunk, fmt.Errorf("invalid unified diff counts or binary text at line %d", p.line)
		}
		body := line[1:]
		if len(p.rest) > 0 && p.rest[0] == '\\' && patchMetadata(p.peek()) == noNewlineMarker {
			if _, err := p.take(); err != nil {
				return hunk, err
			}
			body = body[:len(body)-1]
			if len(body) == 0 {
				return hunk, fmt.Errorf("empty line lacks a newline at patch line %d", p.line)
			}
		}
		hunk.rows = append(hunk.rows, diffRow{kind: kind, text: body})
	}
	if !changed && !(creatingOrDeleting && oldCount == 0 && newCount == 0) {
		return hunk, fmt.Errorf("unified diff hunk has no edits at line %d", p.line)
	}
	return hunk, nil
}

func diffRange(text string) (line, count int, ok bool) {
	start, quantity, hasCount := strings.Cut(text, ",")
	count = 1
	if start == "" || strings.Trim(start, "0123456789") != "" {
		return 0, 0, false
	}
	line, err := strconv.Atoi(start)
	if err != nil || line > maxPatchedFileBytes {
		return 0, 0, false
	}
	if hasCount {
		if quantity == "" || strings.Trim(quantity, "0123456789") != "" {
			return 0, 0, false
		}
		count, err = strconv.Atoi(quantity)
		if err != nil || count > maxHunkRows {
			return 0, 0, false
		}
	}
	if count > 0 {
		if line == 0 {
			return 0, 0, false
		}
		line--
	}
	return line, count, true
}

func applyDiff(current []byte, diff fileDiff) ([]byte, error) {
	if bytes.IndexByte(current, 0) >= 0 {
		return nil, fmt.Errorf("patch input %q is binary", diff.name)
	}
	before, cursor, oldLine, newLine := 0, 0, 0, 0
	after := make([]byte, 0, len(current))
	appendOutput := func(text []byte) error {
		if len(text) == 0 {
			return nil
		}
		if len(after) > 0 && after[len(after)-1] != '\n' {
			return fmt.Errorf("unified diff writes after a line without a newline in %q", diff.name)
		}
		if len(text) > maxPatchedFileBytes-len(after) {
			return fmt.Errorf("patched file %q exceeds %d bytes", diff.name, maxPatchedFileBytes)
		}
		after = append(after, text...)
		return nil
	}
	next := func() bool {
		if cursor == len(current) {
			return false
		}
		length := bytes.IndexByte(current[cursor:], '\n') + 1
		if length == 0 {
			cursor = len(current)
		} else {
			cursor += length
		}
		oldLine++
		return true
	}
	for _, hunk := range diff.hunks {
		if hunk.oldLine < oldLine {
			return nil, fmt.Errorf("overlapping or unordered hunks in %q", diff.name)
		}
		before = cursor
		for oldLine < hunk.oldLine && next() {
			newLine++
		}
		if oldLine != hunk.oldLine || newLine != hunk.newLine {
			return nil, fmt.Errorf("unified diff line number mismatch for %q", diff.name)
		}
		if err := appendOutput(current[before:cursor]); err != nil {
			return nil, err
		}
		for _, row := range hunk.rows {
			if row.kind != '+' {
				before = cursor
				if !next() || !bytes.Equal(current[before:cursor], row.text) {
					return nil, fmt.Errorf("unified diff context mismatch for %q at line %d", diff.name, oldLine)
				}
			}
			if row.kind != '-' {
				if err := appendOutput(row.text); err != nil {
					return nil, err
				}
				newLine++
			}
		}
	}
	if err := appendOutput(current[cursor:]); err != nil {
		return nil, err
	}
	if diff.remove && len(after) != 0 {
		return nil, fmt.Errorf("deleting patch leaves content in %q", diff.name)
	}
	return after, nil
}
