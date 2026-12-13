package pytemp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFallbackAndCache(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	for _, path := range []string{first, second} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	settings := map[string]string{"TMPDIR": filepath.Join(root, "absent"), "TEMP": first, "TMP": second}
	lookup := func(k string) string { return settings[k] }
	var cache Cache
	created, err := cache.New(lookup, root, "sushisoup-claude-")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(created) != first {
		t.Errorf("fallback: %s", created)
	}
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	settings["TMPDIR"] = second
	if _, err := cache.New(lookup, root, "sushisoup-claude-"); !os.IsNotExist(err) {
		t.Errorf("cached choice changed: %v", err)
	}
	created, err = New(settings["TMPDIR"], lookup, root, "sushisoup-build-")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(created) != second {
		t.Errorf("per-call choice did not refresh: %s", created)
	}
	info, err := os.Stat(created)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("scratch mode: %v, %v", info, err)
	}
}
