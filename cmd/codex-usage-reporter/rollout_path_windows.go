package main

import "strings"

func normalizeRolloutPath(path string) string {
	plain, prefixed := strings.CutPrefix(path, "\\\\?\\")
	if !prefixed || len(plain) < 3 || !((plain[0] >= 'A' && plain[0] <= 'Z') || (plain[0] >= 'a' && plain[0] <= 'z')) || plain[1:3] != ":\\" {
		return path
	}
	for _, part := range strings.Split(plain[3:], "\\") {
		if part == "" || strings.ContainsAny(part, "/:") || strings.TrimRight(part, " .") != part {
			return path
		}
	}
	return plain
}
