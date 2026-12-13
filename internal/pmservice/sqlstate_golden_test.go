package pmservice

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestSQLStateClassGolden(t *testing.T) {
	// The shared table's owner retains the Python reference and provenance.
	raw, err := os.ReadFile("../pyerrors/testdata/python-golden/sqlstate_golden_test-1.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err = json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for code, name := range want {
		if got := class(&pgconn.PgError{Code: code}); got != name {
			t.Errorf("%s: want %s got %s", code, name, got)
		}
	}
}
