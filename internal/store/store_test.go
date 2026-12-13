package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIdentity(t *testing.T) {
	valid := map[string]string{"SUSHISOUP_DATABASE_URL": "postgresql://secret@host/db", "SUSHISOUP_RUNNER_ID": " actual-runner ", "SUSHISOUP_MACHINE_ID": "actual-machine"}
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		for _, bad := range []string{"", "  ", "\x1c", "\u3000"} {
			m := map[string]string{}
			for k, v := range valid {
				m[k] = v
			}
			m[key] = bad
			if _, _, e := Environment(func(k string) string { return m[k] }); e == nil {
				t.Fatal(key)
			}
		}
	}
	for _, key := range []string{"SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		for _, bad := range []string{"runner", "runner-id", "runner_id", "machine", "machine-id", "machine_id", "placeholder", "changeme", "change-me", "todo", "example", " TODO ", "\x1crunner\x1c"} {
			m := map[string]string{}
			for k, v := range valid {
				m[k] = v
			}
			m[key] = bad
			if _, _, e := Environment(func(k string) string { return m[k] }); e == nil {
				t.Fatal(bad)
			}
		}
	}

	_, id, e := Environment(func(k string) string { return valid[k] })
	if e != nil || id.Runner != valid["SUSHISOUP_RUNNER_ID"] {
		t.Fatal(id, e)
	}
	valid["SUSHISOUP_DATABASE_URL"] = "https://secret.invalid"
	if _, _, e = Environment(func(k string) string { return valid[k] }); e == nil {
		t.Fatal("scheme")
	}
	for _, database := range []string{
		"postgres://user:CHANGE_ME_PASSWORD@host/secret-value",
		"postgresql://secret-value@host/cHaNgE_mE_dB",
	} {
		valid["SUSHISOUP_DATABASE_URL"] = database
		_, _, err := Environment(func(k string) string { return valid[k] })
		require.IsType(t, &IdentityError{}, err)
		require.EqualError(t, err, "SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env")
	}
}
func TestTimestamp(t *testing.T) {
	if got := Timestamp(time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)); got != "2026-01-02T03:04:05.123456+00:00" {
		t.Fatal(got)
	}
}

func TestIdentityPreservesUnicodeLowerSemantics(t *testing.T) {
	values := map[string]string{"SUSHISOUP_DATABASE_URL": "postgresql://fixture.invalid/fixture", "SUSHISOUP_RUNNER_ID": "machİne", "SUSHISOUP_MACHINE_ID": "actual-machine"}
	_, identity, err := Environment(func(k string) string { return values[k] })
	if err != nil || identity.Runner != values["SUSHISOUP_RUNNER_ID"] {
		t.Fatalf("Unicode identity changed: %v %v", identity, err)
	}
}
