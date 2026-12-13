package pathutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRealPath(t *testing.T) {
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	actual := filepath.Join(root, "actual", "nested")
	if e := os.MkdirAll(actual, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(actual, filepath.Join(root, "alias")); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "file"), []byte("regular"), 0600); e != nil {
		t.Fatal(e)
	}
	for name, target := range map[string]string{"loop-a": "loop-b", "loop-b": "loop-a"} {
		if e := os.Symlink(target, filepath.Join(root, name)); e != nil {
			t.Fatal(e)
		}
	}
	for _, tt := range []struct{ path, want string }{
		{filepath.Join(root, "alias") + "/../missing/tail", filepath.Join(root, "actual/missing/tail")},
		{filepath.Join(root, "alias") + "/absent/../tail", filepath.Join(actual, "tail")},
		{filepath.Join(root, "alias"), actual},
		{filepath.Join(root, "file/x"), filepath.Join(root, "file/x")},
		{filepath.Join(root, "loop-a/x"), filepath.Join(root, "loop-a/x")},
	} {
		got, e := RealPath(tt.path)
		if e != nil || got != tt.want {
			t.Errorf("RealPath(%q)=%q,%v want=%q", tt.path, got, e, tt.want)
		}
	}
}
func TestPathlib(t *testing.T) {
	for path, want := range map[string]string{"": ".", "./a//b.yml": "a/b.yml", "a/../b.yml": "a/../b.yml", "/a/./../b/": "/a/../b", "//a///b": "//a/b", "///a//b": "/a/b"} {
		if got := Pathlib(path); got != want {
			t.Errorf("%q: got=%q want=%q", path, got, want)
		}
	}
}
