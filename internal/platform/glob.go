package platform

import "path"

// MatchPathGlob matches path components using path.Match. A whole **
// component matches any number of path components, including zero.
func MatchPathGlob(pattern, file []string) bool {
	for len(pattern) > 0 {
		part := pattern[0]
		pattern = pattern[1:]
		if part == "**" {
			for i := 0; i <= len(file); i++ {
				if MatchPathGlob(pattern, file[i:]) {
					return true
				}
			}
			return false
		}
		if len(file) == 0 {
			return false
		}
		if ok, _ := path.Match(part, file[0]); !ok {
			return false
		}
		file = file[1:]
	}
	return len(file) == 0
}
