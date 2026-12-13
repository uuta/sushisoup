package gh

import (
	"github.com/uuta/sushisoup/internal/pytext"
	"strings"
)

// RemoteRepository follows app.gh's deliberately narrow urlsplit/scp grammar.
func RemoteRepository(remote string) string {
	parts := func(path string, scp bool) string {
		p := strings.Split(path, "/")
		if len(p) != 2 || p[0] == "" || p[1] == "" {
			return ""
		}
		for _, v := range p {
			if strings.ContainsFunc(v, pytext.Space) || scp && strings.Contains(v, ":") {
				return ""
			}
		}
		if len(p[1]) > 4 {
			p[1] = strings.TrimSuffix(p[1], ".git")
		}
		if p[1] == "" {
			return ""
		}
		if !scp && (p[0] == "." || p[0] == ".." || p[1] == "." || p[1] == "..") {
			return ""
		}
		return strings.Join(p, "/")
	}
	if strings.HasPrefix(remote, "git@github.com:") {
		return parts(strings.TrimPrefix(remote, "git@github.com:"), true)
	}
	remote = strings.TrimLeftFunc(remote, func(r rune) bool { return r <= 32 })
	remote = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(remote)
	scheme, rest, ok := strings.Cut(remote, "://")
	if !ok {
		return ""
	}
	scheme = strings.ToLower(scheme)
	if before, fragment, yes := strings.Cut(rest, "#"); yes {
		if fragment != "" {
			return ""
		}
		rest = before
	}
	if before, query, yes := strings.Cut(rest, "?"); yes {
		if query != "" {
			return ""
		}
		rest = before
	}
	host, path, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	for _, r := range host {
		if r > 127 || r == '[' || r == ']' {
			return ""
		}
	}
	username := ""
	hasUser := false
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		hasUser = true
		username = host[:i]
		host = host[i+1:]
		if strings.Contains(username, ":") {
			return ""
		}
	}
	if name, port, yes := strings.Cut(host, ":"); yes {
		if port != "" {
			return ""
		}
		host = name
	}
	if strings.ToLower(host) != "github.com" || (scheme == "https" && hasUser) || (scheme == "ssh" && (!hasUser || username != "git")) || (scheme != "https" && scheme != "ssh") {
		return ""
	}
	if strings.ContainsAny(path, "%\\") {
		return ""
	}
	return parts(path, false)
}
