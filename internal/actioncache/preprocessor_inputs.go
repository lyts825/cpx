package actioncache

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type ppProof struct {
	objectStack []string
	action      Action
	macros      map[string][]ppMacro
	sensitive   map[string]bool
	command     map[string]bool
	budget      *int
	record      func(localTraversal)
}

const maxPPProofSteps = 1 << 22

func (p ppProof) reserve(tokens int) bool {
	if tokens > maxPPMacroTokens {
		if p.budget != nil {
			*p.budget = -1
		}
		return false
	}
	if p.budget == nil {
		return true
	}
	steps := max(tokens, 1)
	if *p.budget < steps {
		if *p.budget >= 0 {
			*p.budget = -2
		}
		return false
	}
	*p.budget -= steps
	return true
}

func (p ppProof) unprovedHeader(path string) error {
	if p.budget != nil {
		switch *p.budget {
		case -1:
			return fmt.Errorf("%w: preprocessing result exceeds the token limit in %s", errUntracked, path)
		case -2:
			return fmt.Errorf("%w: preprocessing proof exceeds the work limit in %s", errUntracked, path)
		}
	}
	return fmt.Errorf("%w: indirect header spelling in %s", errUntracked, path)
}

// The complete compiler dependency list bounds the macro definitions that
// could have supplied a header name. Check every possible spelling supplied
// by those definitions against the trees already fingerprinted by the action.
func verifyDependencySpellings(a Action, files []fileInput, reads []dependencyRead) error {
	if a.inputState != nil && slices.Equal(a.inputState.proven, files) {
		// Every mutable input was re-read at this boundary. The unchanged
		// bytes and command give the same lexical proof, but a relative
		// lookup into a mutable namespace must still be rechecked.
		for _, lookup := range a.inputState.traversals {
			if !trackedLocalTraversal(a, lookup) {
				return fmt.Errorf("%w: relative header lookup from %s changed", errChanged, lookup.dir)
			}
		}
		return nil
	}
	budget := maxPPProofSteps
	var traversals []localTraversal
	p := ppProof{
		action: a, macros: make(map[string][]ppMacro), command: make(map[string]bool), budget: &budget,
		record: func(lookup localTraversal) { traversals = append(traversals, lookup) },
	}
	sources, err := readPPSources(a.Snapshot, files, reads)
	if err != nil {
		return err
	}
	for i, read := range reads {
		path := read.path.physical
		s := sources[i]
		if s.volatile {
			return fmt.Errorf("%w: time-dependent preprocessor macro in %s", errUntracked, path)
		}
		if s.unsupported {
			return fmt.Errorf("%w: unsupported preprocessing token in %s", errUntracked, path)
		}
		for _, m := range s.macros {
			p.macros[m.name] = append(p.macros[m.name], m)
		}
	}
	p.addCommandMacros()
	p.sensitive = probeMacros(p.macros)
	for i, s := range sources {
		path := reads[i].path.physical
		for _, include := range s.includes {
			if slices.ContainsFunc(include.guards, p.alwaysFalse) || p.inactivePlugin(include) {
				continue
			}
			if err := p.verifyHeader(path, include.operand, include.next, false, 0); err != nil {
				return fmt.Errorf("%w (include %s)", err, describePPTokens(include.operand))
			}
		}
		for _, condition := range s.conditions {
			if err := p.verifyCondition(path, condition, 0, false); err != nil {
				return fmt.Errorf("%w (condition %s)", err, describePPTokens(condition))
			}
		}
	}
	if a.inputState != nil {
		a.inputState.proven = slices.Clone(files)
		a.inputState.traversals = traversals
	}
	return nil
}

// Only accept a paired defined(HEADER) / #include HEADER. The driver
// must prove absence, and no source may supply a header name. An empty
// marker definition cannot form the sole operand of a valid #include.
func (p ppProof) inactivePlugin(include ppInclude) bool {
	if len(include.operand) != 1 || p.action.UndefinedByDriver == nil {
		return false
	}
	name := include.operand[0].text
	if !ppName(name) || ppPredefinedName(name) || p.command[name] {
		return false
	}
	for _, m := range p.macros[name] {
		if m.opaque || m.function || len(m.body) != 0 {
			return false
		}
	}
	for _, guard := range include.guards {
		if len(guard) == 2 && (guard[0].text == "ifdef" || guard[0].text == "defined") && guard[1].text == name ||
			len(guard) == 4 && guard[0].text == "defined" && guard[1].text == "(" && guard[2].text == name && guard[3].text == ")" {
			return p.action.UndefinedByDriver(name)
		}
	}
	return false
}

func describePPTokens(tokens []ppToken) string {
	var text strings.Builder
	for i, token := range tokens {
		if text.Len() >= 120 {
			text.WriteString("…")
			break
		}
		if i > 0 && token.space {
			text.WriteByte(' ')
		}
		text.WriteString(token.text[:min(120, len(token.text))])
	}
	return text.String()
}

func readPPSource(read dependencyRead, cache *HeaderCache) (ppSource, error) {
	data := read.data
	if read.path.immutableKey != "" {
		var err error
		data, err = os.ReadFile(read.path.physical)
		if err != nil {
			return ppSource{}, dependencyError(read.path.physical, err)
		}
	}
	return cache.scan(data), nil
}

type ppRead struct {
	done   chan struct{}
	source ppSource
	err    error
}

func readPPSources(snapshot *SearchSnapshot, files []fileInput, reads []dependencyRead) ([]ppSource, error) {
	sources := make([]ppSource, len(reads))
	if snapshot == nil {
		for i, read := range reads {
			source, err := readPPSource(read, nil)
			if err != nil {
				return nil, err
			}
			sources[i] = source
		}
		return sources, nil
	}
	type pendingRead struct {
		key   string
		index int
	}
	var pending []pendingRead
	results := make([]*ppRead, len(reads))
	for i, read := range reads {
		key := read.path.immutableKey
		if key == "" {
			key = "mutable\x00" + files[i].Digest
		}
		if existing, ok := snapshot.preprocessor.Load(key); ok {
			results[i] = existing.(*ppRead)
			continue
		}
		value, loaded := snapshot.preprocessor.LoadOrStore(key, &ppRead{done: make(chan struct{})})
		results[i] = value.(*ppRead)
		if !loaded {
			pending = append(pending, pendingRead{key: key, index: i})
		}
	}
	if len(pending) > 0 {
		snapshot.ppOnce.Do(func() { snapshot.ppSlots = make(chan struct{}, min(8, runtime.GOMAXPROCS(0))) })
		workers := min(len(pending), cap(snapshot.ppSlots))
		var group sync.WaitGroup
		for worker := range workers {
			group.Go(func() {
				for i := worker; i < len(pending); i += workers {
					item := pending[i]
					result := results[item.index]
					snapshot.ppSlots <- struct{}{}
					result.source, result.err = readPPSource(reads[item.index], snapshot.headers)
					<-snapshot.ppSlots
					if result.err != nil {
						snapshot.preprocessor.CompareAndDelete(item.key, result)
					}
					close(result.done)
				}
			})
		}
		group.Wait()
	}
	for i, result := range results {
		<-result.done
		if result.err != nil {
			return nil, result.err
		}
		sources[i] = result.source
	}
	return sources, nil
}

func (p ppProof) addCommandMacros() {
	args := p.action.Args
	for i := 0; i < len(args); i++ {
		body, ok := strings.CutPrefix(args[i], "-D")
		if !ok {
			continue
		}
		if body == "" && i+1 < len(args) {
			i++
			body = args[i]
		}
		name, value, found := strings.Cut(body, "=")
		if !found {
			value = "1"
		}
		source := scanPreprocessor("#define " + name + " " + value)
		for _, m := range source.macros {
			p.command[m.name] = true
			p.macros[m.name] = append(p.macros[m.name], m)
		}
	}
}

// Only skip a positive include when a simple guard is false for all possible
// command-line macro definitions. An undefined macro contributes zero. All
// probe expressions are checked independently, even inside uncertain guards.
func (p ppProof) alwaysFalse(tokens []ppToken) bool {
	valid, falseGuard := p.checkGuard(tokens, 0)
	return valid && falseGuard
}

func (p ppProof) checkGuard(tokens []ppToken, depth int) (valid, falseGuard bool) {
	if depth == maxPPExpansionDepth || len(tokens) > maxPPMacroTokens {
		return false, false
	}
	for len(tokens) > 1 && tokens[0].text == "(" {
		_, end, ok := ppArguments(tokens)
		if !ok || end != len(tokens) {
			break
		}
		tokens = tokens[1 : len(tokens)-1]
	}
	nesting, conjunction := 0, -1
	for i, token := range tokens {
		switch token.text {
		case "(":
			nesting++
		case ")":
			nesting--
		case "?", "|", "&", "or", ",":
			if nesting == 0 {
				if token.text == "&" && i+1 < len(tokens) && tokens[i+1].text == "&" && !tokens[i+1].space {
					conjunction = i
				} else if conjunction != i-1 || token.text != "&" {
					return false, false
				}
			}
		}
	}
	if conjunction >= 0 {
		validLeft, falseLeft := p.checkGuard(tokens[:conjunction], depth+1)
		validRight, falseRight := p.checkGuard(tokens[conjunction+2:], depth+1)
		return validLeft && validRight, falseLeft || falseRight
	}
	if len(tokens) == 2 && tokens[0].text == "defined" && ppName(tokens[1].text) ||
		len(tokens) == 4 && tokens[0].text == "defined" && tokens[1].text == "(" && ppName(tokens[2].text) && tokens[3].text == ")" {
		return true, false
	}
	if len(tokens) == 1 {
		values := p.numericValues(tokens[0].text)
		return len(values) != 0, slices.Equal(values, []int64{0})
	}
	if len(tokens) != 3 && len(tokens) != 4 {
		return false, false
	}
	op := tokens[1].text
	if len(tokens) == 4 {
		if tokens[2].space || tokens[2].text != "=" {
			return false, false
		}
		op += "="
	}
	left, right := p.numericValues(tokens[0].text), p.numericValues(tokens[len(tokens)-1].text)
	if len(left) == 0 || len(right) == 0 {
		return false, false
	}
	for _, a := range left {
		for _, b := range right {
			if !falseComparison(op, a, b) {
				return true, false
			}
		}
	}
	return true, true
}

func falseComparison(operator string, a, b int64) bool {
	switch operator {
	case ">=":
		return a < b
	case "<=":
		return a > b
	case ">":
		return a <= b
	case "<":
		return a >= b
	case "==":
		return a != b
	case "!=":
		return a == b
	default:
		return false
	}
}

func (p ppProof) numericValues(token string) []int64 {
	if n, err := strconv.ParseInt(token, 0, 64); err == nil && n >= 0 {
		return []int64{n}
	}
	if !p.command[token] {
		return nil
	}
	values := []int64{0}
	for _, m := range p.macros[token] {
		if m.function || len(m.body) != 1 {
			return nil
		}
		n, err := strconv.ParseInt(m.body[0].text, 0, 64)
		if err != nil || n < 0 {
			return nil
		}
		if !slices.Contains(values, n) {
			values = append(values, n)
		}
	}
	return values
}

func probeName(name string) bool {
	return name == "__has_include" || name == "__has_include_next" || name == "__has_embed"
}

func probeMacros(macros map[string][]ppMacro) map[string]bool {
	reverse := make(map[string][]string)
	queued := make(map[string]bool)
	queue := []string{"__has_include", "__has_include_next", "__has_embed", "##"}
	for _, name := range queue {
		queued[name] = true
	}
	for name, definitions := range macros {
		for _, m := range definitions {
			for _, token := range m.body {
				if _, defined := macros[token.text]; defined || queued[token.text] {
					reverse[token.text] = append(reverse[token.text], name)
				}
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, name := range reverse[queue[i]] {
			if !queued[name] {
				queued[name] = true
				queue = append(queue, name)
			}
		}
	}
	return queued
}

const maxPPExpansionDepth = 24

func (p ppProof) verifyCondition(path string, tokens []ppToken, depth int, expanded bool) error {
	if !p.reserve(len(tokens)) {
		return p.unprovedHeader(path)
	}
	for i := 0; i < len(tokens); i++ {
		name := tokens[i].text
		tail := tokens[i+1:]
		if timeMacro(name) {
			return fmt.Errorf("%w: time-dependent preprocessor macro in %s", errUntracked, path)
		}
		if name == "defined" && len(tail) > 0 {
			if tail[0].text == "(" && len(tail) >= 3 && tail[2].text == ")" {
				i += 3
			} else {
				i++
			}
			continue
		}
		if probeName(name) {
			args, end, ok := ppArguments(tail)
			if !ok || len(args) != 1 {
				return p.unprovedHeader(path)
			}
			if err := p.verifyHeader(path, args[0], name == "__has_include_next", expanded, depth); err != nil {
				return err
			}
			i += end
			continue
		}
		if !p.sensitive[name] {
			continue
		}
		if depth == maxPPExpansionDepth {
			return p.unprovedHeader(path)
		}
		for _, m := range p.macros[name] {
			// The replacement of an object-like macro cannot expand that
			// same macro again during rescanning. A union of definitions
			// from several stdint.h files can otherwise form a cycle.
			// Check each alternative and any caller-supplied argument list.
			nested := p
			if !m.function && (len(tail) == 0 || tail[0].text != "(") {
				if slices.Contains(p.objectStack, name) {
					continue
				}
				nested.objectStack = append(p.objectStack, name)
			}
			bodies, remaining, applies, ok := p.expandPPMacro(m, tail, depth)
			if !applies {
				continue
			}
			if !ok {
				return p.unprovedHeader(path)
			}
			for _, body := range bodies {
				// Ordinary replacements finish within their own token span.
				// A chain that produces a probe name can consume argument
				// lists from the caller, as in FORWARD(NAME)(<optional.h>).
				if len(remaining) > 0 && remaining[0].text == "(" && slices.ContainsFunc(body, func(t ppToken) bool { return p.sensitive[t.text] }) {
					end := 0
					for end < len(remaining) && remaining[end].text == "(" {
						_, length, ok := ppArguments(remaining[end:])
						if !ok {
							return p.unprovedHeader(path)
						}
						end += length
					}
					if !p.reserve(len(body) + end) {
						return p.unprovedHeader(path)
					}
					body = append(append([]ppToken(nil), body...), remaining[:end]...)
				}
				if err := nested.verifyCondition(path, body, depth+1, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (p ppProof) verifyHeader(path string, tokens []ppToken, next, expanded bool, depth int) error {
	if len(tokens) == 0 || depth == maxPPExpansionDepth || !p.reserve(len(tokens)) {
		return p.unprovedHeader(path)
	}
	name := tokens[0].text
	var spelling string
	quoted := len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"'
	switch {
	case quoted:
		spelling = name[1 : len(name)-1]
	case name == "<":
		for i, token := range tokens[1:] {
			if token.text == ">" {
				return p.verifyAngleHeader(path, tokens[1:i+1], next, expanded, token.space)
			}
		}
		return p.unprovedHeader(path)
	default:
		checked := false
		for _, m := range p.macros[name] {
			bodies, remaining, applies, ok := p.expandPPMacro(m, tokens[1:], depth)
			if !applies {
				continue
			}
			if !ok {
				return p.unprovedHeader(path)
			}
			checked = true
			for _, body := range bodies {
				if !p.reserve(len(body) + len(remaining)) {
					return p.unprovedHeader(path)
				}
				combined := append(append([]ppToken(nil), body...), remaining...)
				if err := p.verifyHeader(path, combined, next, true, depth+1); err != nil {
					return err
				}
			}
		}
		if checked {
			return nil
		}
		return p.unprovedHeader(path)
	}
	return p.verifySpelling(path, spelling, quoted, next)
}

func (p ppProof) verifySpelling(path, spelling string, quoted, next bool) error {
	if len(spelling) > maxHeaderSpellingBytes {
		return p.unprovedHeader(path)
	}
	if spelling == "" || strings.ContainsAny(spelling, "\"\x00\r\n") || !trackedHeader(p.action, path, spelling, quoted, next, p.record) {
		return fmt.Errorf("%w: header lookup %q in %s may leave tracked trees", errUntracked, spelling, path)
	}
	return nil
}

const (
	maxHeaderSpellings     = 64
	maxHeaderSpellingBytes = 1 << 15
)

func (p ppProof) verifyAngleHeader(path string, tokens []ppToken, next, expanded, endSpace bool) error {
	if !expanded {
		var spelling strings.Builder
		for _, token := range tokens {
			if spelling.Len()+len(token.text) > maxHeaderSpellingBytes {
				return p.unprovedHeader(path)
			}
			if token.space {
				spelling.WriteByte(' ')
			}
			spelling.WriteString(token.text)
		}
		return p.verifyAngleSpelling(path, spelling.String(), next, endSpace)
	}
	spellings := []string{""}
	for i, token := range tokens {
		followedByParen := i+1 < len(tokens) && tokens[i+1].text == "("
		fragments, ok := p.headerFragments(token.text, followedByParen, 0)
		if !ok || len(spellings)*len(fragments) > maxHeaderSpellings {
			return p.unprovedHeader(path)
		}
		var combined []string
		for _, spelling := range spellings {
			if token.space {
				spelling += " "
			}
			for _, fragment := range fragments {
				if len(spelling)+len(fragment) > maxHeaderSpellingBytes || !p.reserve(1) {
					return p.unprovedHeader(path)
				}
				combined = append(combined, spelling+fragment)
			}
		}
		spellings = combined
	}
	for _, spelling := range spellings {
		if err := p.verifyAngleSpelling(path, spelling, next, endSpace); err != nil {
			return err
		}
	}
	return nil
}

func (p ppProof) verifyAngleSpelling(path, spelling string, next, endSpace bool) error {
	if endSpace {
		spelling += " "
	}
	// Check both forms if whitespace can occur at the edges of a header name.
	if err := p.verifySpelling(path, spelling, false, next); err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(spelling); trimmed != spelling {
		return p.verifySpelling(path, trimmed, false, next)
	}
	return nil
}

// A macro used inside an expanded angle name can itself expand. For example,
// libc may redirect fcntl to fcntl64 within an argument to __has_include.
// Allow finite identifier aliases and check both defined and undefined forms.
func (p ppProof) headerFragments(name string, followedByParen bool, depth int) ([]string, bool) {
	if depth == maxPPExpansionDepth || isPPBuiltin(name) || !p.reserve(1) {
		return nil, false
	}
	fragments := []string{name}
	for _, m := range p.macros[name] {
		if m.function && !followedByParen {
			continue
		}
		if m.function || len(m.body) != 1 || !ppName(m.body[0].text) {
			return nil, false
		}
		if m.body[0].text == name {
			continue
		}
		alternative, ok := p.headerFragments(m.body[0].text, followedByParen, depth+1)
		if !ok {
			return nil, false
		}
		for _, spelling := range alternative {
			if !slices.Contains(fragments, spelling) {
				fragments = append(fragments, spelling)
			}
		}
		if len(fragments) > maxHeaderSpellings {
			return nil, false
		}
	}
	return fragments, true
}

func isPPBuiltin(name string) bool {
	switch name {
	case "__FILE__", "__BASE_FILE__", "__FILE_NAME__", "__VERSION__", "__clang_version__":
		return true
	default:
		return timeMacro(name)
	}
}

func trackedHeader(a Action, including, spelling string, quoted, next bool, record func(localTraversal)) bool {
	if verifyDepfilePath(spelling) != nil {
		return false
	}
	spelling = strings.ReplaceAll(spelling, "\\", "/")
	a.noteManagementLookup(spelling)
	if strings.HasPrefix(spelling, "/") || len(spelling) >= 2 && spelling[1] == ':' {
		return false
	}
	parts := strings.Split(spelling, "/")
	if runtime.GOOS == "windows" {
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				continue
			}
			// Win32 streams, device names, and trailing dots/spaces do not
			// name ordinary entries in the fingerprinted directory tree.
			if !filepath.IsLocal(part) || strings.ContainsRune(part, ':') || strings.TrimRight(part, ". ") != part {
				return false
			}
		}
	}
	for _, part := range parts {
		if part == ".." {
			// A present quote-relative candidate shadows every later search
			// root, including compiler-provided subdirectories of its sysroot.
			if !quoted || next {
				return false
			}
			lookup := localTraversal{dir: filepath.Dir(including), spelling: spelling}
			ok, frozen := proveLocalTraversal(a, lookup)
			if ok && !frozen && record != nil {
				record(lookup)
			}
			return ok
		}
	}
	header := filepath.FromSlash(path.Clean(spelling))
	if quoted && !next && !trackedOrdinaryHeader(a, filepath.Dir(including), header) {
		return false
	}
	for _, root := range a.SearchRoots {
		if !trackedOrdinaryHeader(a, root, header) {
			return false
		}
	}
	return true
}

type headerDirectory struct {
	tracked     bool
	restriction []string
}

func trackedOrdinaryHeader(a Action, dir, header string) bool {
	var coverage headerDirectory
	var known bool
	if a.inputState != nil {
		coverage, known = a.inputState.dirs[dir]
	}
	if !known {
		coverage = ordinaryHeaderDirectory(a, dir)
		if a.inputState != nil {
			if a.inputState.dirs == nil {
				a.inputState.dirs = make(map[string]headerDirectory)
			}
			a.inputState.dirs[dir] = coverage
		}
	}
	if coverage.tracked {
		first, _, _ := strings.Cut(header, string(filepath.Separator))
		if !slices.Contains(coverage.restriction, pathID(first)) {
			return true
		}
	}
	return trackedCandidate(a, dir, header)
}

// Ordinary relative header names have no parent traversal. A tracked
// directory covers its descendants except where a reserved workspace path
// would have been omitted from the search snapshot.
func ordinaryHeaderDirectory(a Action, dir string) headerDirectory {
	if immutable(a, dir) {
		return headerDirectory{tracked: true}
	}
	if !mutable(a, dir) {
		return headerDirectory{}
	}
	coverage := headerDirectory{tracked: true}
	if reserved(a, dir) {
		return coverage
	}
	for _, excluded := range excludedPaths(a) {
		if !under(dir, excluded) {
			continue
		}
		relative, err := filepath.Rel(dir, excluded)
		if err != nil {
			return headerDirectory{}
		}
		first, _, _ := strings.Cut(relative, string(filepath.Separator))
		coverage.restriction = append(coverage.restriction, pathID(first))
	}
	return coverage
}

func trackedCandidate(a Action, dir, header string) bool {
	path := actionPath(dir, header)
	return mutable(a, path) || immutable(a, path)
}

type localTraversal struct {
	dir      string
	spelling string
}

type immutableTraversal struct {
	root, digest string
	lookup       localTraversal
}

type traversalRead struct {
	done   chan struct{}
	frozen bool
}

func proveLocalTraversal(a Action, lookup localTraversal) (ok, frozen bool) {
	var key immutableTraversal
	for _, root := range a.ImmutableRoots {
		if under(root.Path, lookup.dir) {
			key = immutableTraversal{root.Path, root.Digest, lookup}
			break
		}
	}
	if a.Snapshot == nil || key.root == "" {
		return checkLocalTraversal(a, lookup, key.root)
	}
	value, loaded := a.Snapshot.traversals.Load(key)
	if !loaded {
		value, loaded = a.Snapshot.traversals.LoadOrStore(key, &traversalRead{done: make(chan struct{})})
	}
	pending := value.(*traversalRead)
	if loaded {
		<-pending.done
		if pending.frozen {
			return true, true
		}
		return checkLocalTraversal(a, lookup, key.root)
	}
	ok, frozen = checkLocalTraversal(a, lookup, key.root)
	pending.frozen = ok && frozen
	if !pending.frozen {
		a.Snapshot.traversals.CompareAndDelete(key, pending)
	}
	close(pending.done)
	return ok, frozen
}

func trackedLocalTraversal(a Action, lookup localTraversal) bool {
	ok, _ := checkLocalTraversal(a, lookup, "")
	return ok
}

func checkLocalTraversal(a Action, lookup localTraversal, frozenRoot string) (ok, frozen bool) {
	dir := lookup.dir
	resolved, err := resolvePath(dir)
	if err != nil || !trackedCandidate(a, resolved, ".") {
		return false, false
	}
	frozen = frozenRoot != "" && under(frozenRoot, resolved)
	for _, part := range strings.Split(lookup.spelling, "/") {
		if part == "" || part == "." {
			continue
		}
		var parent os.FileInfo
		parent, err = os.Stat(resolved)
		if err != nil || !parent.IsDir() {
			return false, false
		}
		dir = filepath.Join(dir, part)
		resolved, err = resolvePath(filepath.Join(resolved, part))
		if err != nil || !trackedCandidate(a, dir, ".") || !trackedCandidate(a, resolved, ".") {
			return false, false
		}
		frozen = frozen && under(frozenRoot, dir) && under(frozenRoot, resolved)
	}
	clean, err := resolvePath(dir)
	if err != nil || pathID(clean) != pathID(resolved) {
		return false, false
	}
	info, err := os.Stat(resolved)
	return err == nil && info.Mode().IsRegular(), frozen
}
