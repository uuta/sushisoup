package reviewprocess

import (
	"path/filepath"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const opencodeReviewConfig = `{"update":"disable","agents":{"sushisoup-review":{"mode":"primary","permissions":[
 {"action":"*","resource":"*","effect":"deny"},
 {"action":"read","resource":"*","effect":"allow"},
 {"action":"grep","resource":"*","effect":"allow"},
 {"action":"glob","resource":"*","effect":"allow"},
 {"action":"shell","resource":"git show *","effect":"allow"},
 {"action":"shell","resource":"git diff *","effect":"allow"},
 {"action":"shell","resource":"git log *","effect":"allow"},
 {"action":"shell","resource":"git status *","effect":"allow"}
]}}}`

func opencodeDirectories(home string) []string {
	return []string{pathutil.Join(home, ".local/share/opencode"), pathutil.Join(home, ".local/state/opencode"), pathutil.Join(home, ".cache/opencode")}
}

func opencodeSandboxArgv(argv []string, scratch, home, platform string, available bool) ([]string, error) {
	if platform != "darwin" || !available {
		return nil, executionError(reviewprotocol.CodeOpencodeReadOnlySandboxUnavailable)
	}
	if !filepath.IsAbs(home) {
		return nil, executionError(reviewprotocol.CodeOpencodeReadOnlySandboxUnavailable)
	}
	profile := `(version 1)(allow default)(deny file-write*)(allow file-write*`
	for _, path := range append([]string{scratch}, opencodeDirectories(home)...) {
		resolved, err := pathutil.RealPath(path)
		if err != nil {
			return nil, fileError(err)
		}
		quoted, err := pyjson.Encode(resolved, pyjson.ASCII)
		if err != nil {
			return nil, err
		}
		profile += "(subpath " + string(quoted) + ")"
	}
	profile += ")"
	return append([]string{"/usr/bin/sandbox-exec", "-p", profile}, argv...), nil
}
