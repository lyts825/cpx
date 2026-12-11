package platform

import "path"

// MatchPathGlob matches path components using path.Match. A whole **
// component matches any number of path components, including zero.
func MatchPathGlob(pattern, file []string) bool {
	patternIndex, fileIndex := 0, 0
	star, starEnd := -1, 0
	for fileIndex < len(file) {
		if patternIndex < len(pattern) {
			part := pattern[patternIndex]
			if part == "**" {
				star, starEnd = patternIndex, fileIndex
				patternIndex++
				continue
			}
			if ok, _ := path.Match(part, file[fileIndex]); ok {
				patternIndex++
				fileIndex++
				continue
			}
		}
		if star == -1 {
			return false
		}
		// Extend the last recursive wildcard by one component and retry its suffix.
		starEnd++
		fileIndex, patternIndex = starEnd, star+1
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == "**" {
		patternIndex++
	}
	return patternIndex == len(pattern)
}
