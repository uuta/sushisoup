package pyerrors_test

import (
	"os"
	"path/filepath"
	"testing"
)

func readGolden(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "python-golden", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
