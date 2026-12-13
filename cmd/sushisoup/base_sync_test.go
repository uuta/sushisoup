package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestBaseSyncRegistration(t *testing.T) {
	run := isolatedRun(t)
	t.Parallel()
	for _, args := range [][]string{nil, {"unknown"}} {
		var out, errout bytes.Buffer
		if code := run(args, &out, &errout); code != 2 || !strings.Contains(errout.String(), "base-sync") {
			t.Fatalf("exit=%d stderr=%s", code, errout.String())
		}
	}
	var out, errout bytes.Buffer
	if code := run([]string{"base-sync", "--help"}, &out, &errout); code != 0 || !strings.Contains(out.String(), "diagnose|integrate|abort|push") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errout.String())
	}
}
