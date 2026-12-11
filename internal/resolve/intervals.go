package resolve

import "math"

// Each registry or path contributes a contiguous section of a package's
// catalog, ordered by SemVer and recipe revision. Half-open intervals over
// those ranks are the exact projection of a SemVer constraint onto the
// authenticated catalog. Prerelease exclusions, disjunctions, and multiple
// revisions can produce several intervals. Rank zero means absent.
type versionInterval struct{ lo, hi int }

type versionSet []versionInterval

var allVersions = versionSet{{0, math.MaxInt}}

func exactVersion(rank int) versionSet {
	return versionSet{{rank, rank + 1}}
}

func (s versionSet) contains(rank int) bool {
	for _, span := range s {
		if rank < span.hi {
			return span.lo <= rank
		}
	}
	return false
}

func (s versionSet) intersection(other versionSet) versionSet {
	var result versionSet
	for i, j := 0, 0; i < len(s) && j < len(other); {
		a, b := s[i], other[j]
		if lo, hi := max(a.lo, b.lo), min(a.hi, b.hi); lo < hi {
			result = append(result, versionInterval{lo, hi})
		}
		if a.hi <= b.hi {
			i++
		}
		if b.hi <= a.hi {
			j++
		}
	}
	return result
}

func (s versionSet) complement() versionSet {
	var result versionSet
	lo := 0
	for _, span := range s {
		if lo < span.lo {
			result = append(result, versionInterval{lo, span.lo})
		}
		lo = span.hi
	}
	if lo < math.MaxInt {
		result = append(result, versionInterval{lo, math.MaxInt})
	}
	return result
}

func (s versionSet) subsetOf(other versionSet) bool {
	for _, span := range s {
		for len(other) > 0 && other[0].hi <= span.lo {
			other = other[1:]
		}
		if len(other) == 0 || other[0].lo > span.lo || other[0].hi < span.hi {
			return false
		}
	}
	return true
}

func (s versionSet) overlaps(other versionSet) bool {
	for len(s) > 0 && len(other) > 0 {
		a, b := s[0], other[0]
		switch {
		case a.hi <= b.lo:
			s = s[1:]
		case b.hi <= a.lo:
			other = other[1:]
		default:
			return true
		}
	}
	return false
}
