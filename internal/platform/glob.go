package platform

import "path"

// MatchPathGlob 按路径分量调用 path.Match。独立的双星号可以匹配零个或多个分量，
// 普通通配符不会跨目录。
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
		// 双星号先按空串尝试。后缀失配时，让最近的双星号多吞一个分量并重新匹配后缀。
		starEnd++
		fileIndex, patternIndex = starEnd, star+1
	}
	// 路径已耗尽，剩下的模式只有全部为双星号时才可能匹配。
	for patternIndex < len(pattern) && pattern[patternIndex] == "**" {
		patternIndex++
	}
	return patternIndex == len(pattern)
}
