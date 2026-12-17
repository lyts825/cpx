package resolve

import "math"

// versionInterval 用左闭右开区间表示同一个包的连续候选编号。每个来源按版本和修订排列，
// 预发布排除、多个修订或组合约束可能把满足条件的编号分成多段。编号 0 表示不选该包。
type versionInterval struct{ lo, hi int }

// versionSet 由按起点升序排列的互不相交区间组成，相邻区间在构造时合并。
// 后续包含判断依赖这一约定，无需逐个枚举版本。
type versionSet []versionInterval

// allVersions 保留尚未加入候选表的编号，使已有约束取补集时也能涵盖后续发现的来源。
var allVersions = versionSet{{0, math.MaxInt}}

// exactVersion 用长度为 1 的区间表示一次确定的选择。
func exactVersion(rank int) versionSet {
	return versionSet{{rank, rank + 1}}
}

// contains 只需检查首个右端点大于待查编号的区间，之后的区间起点只会更大。
func (s versionSet) contains(rank int) bool {
	for _, span := range s {
		if rank < span.hi {
			return span.lo <= rank
		}
	}
	return false
}

// intersection 同步扫描两组有序区间，保留非空交集。先耗尽哪段就推进哪侧，
// 右端相同则同时推进。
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

// complement 从编号 0 起收集各区间间的空隙，最后补上末段之后的范围。
// 空集的补集自然包含“不选该包”这一状态。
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

// subsetOf 检查每一段是否被另一集合中的一整段覆盖。已越过的区间无需回看。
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

// overlaps 只判断两集合是否有共同候选，遇到首个重叠区间即可停止，无需分配交集。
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
