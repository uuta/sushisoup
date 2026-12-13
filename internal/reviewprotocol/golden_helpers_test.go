package reviewprotocol_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func jsonText(v any) string {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return string(b)
}
func readGolden(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "python-golden", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
