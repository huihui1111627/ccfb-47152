package engine

import "regexp"

// matchRegexp compiles (and caches) the anchored pattern produced by LIKE.
// Patterns are built from user literals with regex metacharacters quoted, so
// the cache key space is bounded by statement count in practice.
var likeCache = make(map[string]*regexp.Regexp)

func matchRegexp(pattern, s string) bool {
	re, ok := likeCache[pattern]
	if !ok {
		re = regexp.MustCompile(pattern)
		likeCache[pattern] = re
	}
	return re.MatchString(s)
}
