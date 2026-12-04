package engine

import (
	"sort"
	"strconv"
)

func parseFloatLenient(s string) (float64, error) {
	return strconv.ParseFloat(s, 64)
}

// searchInt64 returns the index of x in sorted s or the insertion point.
func searchInt64(s []int64, x int64) int {
	return sort.Search(len(s), func(i int) bool { return s[i] >= x })
}

// isKeyword reports whether an identifier token is a SQL keyword we care
// about. Parsing is case-insensitive.
func isKeyword(s string, words ...string) bool {
	u := upperASCII(s)
	for _, w := range words {
		if u == w {
			return true
		}
	}
	return false
}

func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}
