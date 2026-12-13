package runnotify

import (
	"errors"
	"fmt"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"os"
	"path/filepath"
	"testing"
)

func TestActualGHExitStillDecodesText(t *testing.T) {
	for _, code := range []int{0, 1, 124, 127} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
				t.Setenv(key, "")
			}
			if e := os.WriteFile(filepath.Join(dir, "gh"), []byte(fmt.Sprintf("#!/bin/sh\nprintf '\\377' >&2\nexit %d\n", code)), 0700); e != nil {
				t.Fatal(e)
			}
			result := gh.Run([]string{"label", "create", "fixture"})
			var typed *reviewprotocol.Error
			if result.Code != code || !errors.As(DecodeGH(result), &typed) || typed.Class != "UnicodeDecodeError" {
				t.Fatalf("code %d: result=%+v error=%v", code, result, DecodeGH(result))
			}
		})
	}
}
func TestGHLaunchFailureHasNoCapturedStreams(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	result := gh.Run([]string{"label", "create", "fixture"})
	if result.Code != 127 || result.HasTextStreams() || DecodeGH(result) != nil {
		t.Fatalf("%+v", result)
	}
}
