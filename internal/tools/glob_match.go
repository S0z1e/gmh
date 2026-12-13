package tools

import (
	"path/filepath"
	"strings"
)

// matchGlob matches a slash-separated path against a glob pattern where
// "**" crosses directories and "*" / "?" match within one segment.
// A pattern with no slash (e.g. "*.go") matches the basename at any depth,
// matching ripgrep's -g behaviour so both backends agree.
func matchGlob(pattern, path string) bool {
	if !strings.Contains(pattern, "/") {
		base := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			base = path[i+1:]
		}
		ok, err := filepath.Match(pattern, base)
		return err == nil && ok
	}
	return matchGlobSegs(strings.Split(pattern, "/"), path)
}

func matchGlobSegs(pSegs []string, path string) bool {
	if len(pSegs) == 1 {
		base := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			base = path[i+1:]
		}
		ok, err := filepath.Match(pSegs[0], base)
		return err == nil && ok
	}
	return matchSegs(pSegs, strings.Split(path, "/"))
}

// Dynamic matching avoids exponential backtracking through repeated **.
func matchSegs(p, f []string) bool {
	n := len(f) + 1
	var prevStack, nextStack [32]bool
	var prev, next []bool
	if n <= len(prevStack) {
		prev = prevStack[:n]
		next = nextStack[:n]
	} else {
		prev = make([]bool, n)
		next = make([]bool, n)
	}
	prev[0] = true
	for _, segment := range p {
		clear(next)
		if segment == "**" {
			next[0] = prev[0]
			for j := 1; j <= len(f); j++ {
				next[j] = prev[j] || next[j-1]
			}
		} else {
			for j := 1; j <= len(f); j++ {
				if !prev[j-1] {
					continue
				}
				if segment == "*" {
					next[j] = true
					continue
				}
				matched, err := filepath.Match(segment, f[j-1])
				next[j] = err == nil && matched
			}
		}
		prev, next = next, prev
	}
	return prev[len(f)]
}
