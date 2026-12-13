// Package pyshlex renders the POSIX shell arguments used by Python shlex.
package pyshlex

import "strings"

func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
func Join(args []string) string {
	out := make([]string, len(args))
	for i, s := range args {
		out[i] = Quote(s)
	}
	return strings.Join(out, " ")
}
