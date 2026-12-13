package gittext

import (
	"errors"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"os"
	"path/filepath"
	"testing"
)

func TestDecodeBeforeExitStatus(t *testing.T) {
	for _, status := range []string{"0", "1"} {
		for _, stream := range []string{"1", "2"} {
			t.Run(status+"/"+stream, func(t *testing.T) {
				dir := t.TempDir()
				program := filepath.Join(dir, "git")
				script := "#!/bin/sh\nprintf '\\377' >&" + stream + "\nexit " + status + "\n"
				if e := os.WriteFile(program, []byte(script), 0700); e != nil {
					t.Fatal(e)
				}
				_, e := Text(program, []string{"HOME=" + dir, "PATH=" + dir}, dir, "diff")
				var typed *reviewprotocol.Error
				if !errors.As(e, &typed) || typed.Class != "UnicodeDecodeError" {
					t.Fatalf("got %v; want UnicodeDecodeError", e)
				}
			})
		}
	}
}
func TestUniversalNewlines(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "git")
	if e := os.WriteFile(program, []byte("#!/bin/sh\nprintf 'a\\r\\nb\\rc\\n'\n"), 0700); e != nil {
		t.Fatal(e)
	}
	got, e := Text(program, []string{"HOME=" + dir, "PATH=" + dir}, dir, "show")
	if e != nil || got != "a\nb\nc\n" {
		t.Fatalf("%q %v", got, e)
	}
}
