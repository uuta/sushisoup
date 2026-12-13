package pyerrors_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/uuta/sushisoup/internal/pyerrors"
)

func TestSQLStateGolden(t *testing.T) {
	raw := []byte(readGolden(t, "sqlstate_golden_test-1"))
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pyerrors.PostgresClasses, want) {
		t.Fatal("SQLSTATE class table differs from frozen psycopg reference")
	}
}
