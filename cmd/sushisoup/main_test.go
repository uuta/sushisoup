package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/version"
)

type fakeSchema struct {
	version int
	dirty   bool
	err     error
}

func (f fakeSchema) Schema(context.Context) (int, bool, error) { return f.version, f.dirty, f.err }
func (f fakeSchema) Close()                                    {}
func identity(key string) string {
	switch key {
	case "SUSHISOUP_DATABASE_URL":
		return "postgres://secret-value@localhost/db"
	case "SUSHISOUP_RUNNER_ID":
		return "actual-runner"
	case "SUSHISOUP_MACHINE_ID":
		return "actual-machine"
	}
	return ""
}
func TestDoctor(t *testing.T) {
	expected := sushisoup.ExpectedSchemaVersion()
	noMissingTools := func() []string { return nil }
	for _, tc := range []struct {
		name       string
		schema     fakeSchema
		get        func(string) string
		want       int
		wantOutput string
		wantOpen   bool
	}{
		{"current", fakeSchema{version: expected}, identity, 0, "dirty=false", true},
		{"behind", fakeSchema{version: expected - 1}, identity, 1, "doctor: schema version mismatch (run 'sushisoup db migrate')", true},
		{"ahead", fakeSchema{version: expected + 1}, identity, 1, "doctor: schema version mismatch (run 'sushisoup db migrate')", true},
		{"dirty", fakeSchema{version: expected, dirty: true}, identity, 1, "doctor: schema is dirty", true},
		{"query-error", fakeSchema{err: errors.New("secret-value")}, identity, 1, "doctor: schema check failed (ensure migrations are initialized with 'sushisoup db migrate')", true},
		{"missing", fakeSchema{}, func(string) string { return "" }, 1, "doctor: SUSHISOUP_DATABASE_URL is required and must be non-empty", false},
		{"placeholder", fakeSchema{}, func(k string) string {
			if k == "SUSHISOUP_DATABASE_URL" {
				return "postgres://change_me_user:secret-value@localhost/db"
			}
			return identity(k)
		}, 1, "doctor: SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			opened := false
			got := doctor(context.Background(), &b, tc.get, noMissingTools, func(context.Context) (schemaStore, error) { opened = true; return tc.schema, nil })
			if got != tc.want || !strings.Contains(b.String(), tc.wantOutput) {
				t.Fatalf("exit=%d: %s", got, b.String())
			}
			if strings.Contains(b.String(), "secret-value") {
				t.Fatal("secret leaked")
			}
			if opened != tc.wantOpen {
				t.Fatalf("connection attempted=%t, want %t", opened, tc.wantOpen)
			}
		})
	}
	var b bytes.Buffer
	if got := doctor(context.Background(), &b, identity, noMissingTools, func(context.Context) (schemaStore, error) { return nil, errors.New("secret-value") }); got != 1 || b.String() != "doctor: database connection failed (check SUSHISOUP_DATABASE_URL and ensure PostgreSQL 17 is running)\n" {
		t.Fatal(b.String())
	}
}

func TestDoctorRedactsEnvironmentLoadError(t *testing.T) {
	var b bytes.Buffer
	load := func() (runtimeenv.Environment, error) {
		return runtimeenv.Environment{}, errors.New("secret-value")
	}
	if got := runWithEnvironment([]string{"doctor"}, load, &b, &b); got != 1 || b.String() != "doctor: invalid environment configuration\n" {
		t.Fatalf("exit=%d: %s", got, b.String())
	}
}

func TestDoctorReportsPlaceholderBeforeBlankIdentity(t *testing.T) {
	const want = "doctor: SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env\n"
	for _, key := range []string{"SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		t.Run(key, func(t *testing.T) {
			load := fixtureLoader(t.TempDir(), runtimeenv.FileKey+"=",
				"SUSHISOUP_RUNNER_ID=actual-runner",
				"SUSHISOUP_MACHINE_ID=actual-machine",
				"SUSHISOUP_DATABASE_URL=postgres://secret-value@localhost/cHaNgE_mE_DB",
				key+"=",
			)
			var b bytes.Buffer
			if got := runWithEnvironment([]string{"doctor"}, load, &b, &b); got != 1 || b.String() != want {
				t.Fatalf("exit=%d: %s", got, b.String())
			}
		})
	}
}

func TestCLI(t *testing.T) {
	run := isolatedRun(t)
	for _, args := range [][]string{nil, {"unknown"}} {
		var b bytes.Buffer
		if run(args, &b, &b) != 2 || !strings.Contains(b.String(), "usage:") {
			t.Fatal(b.String())
		}
	}
	for _, commit := range []string{"unknown", "abc123"} {
		old := version.Commit
		version.Commit = commit
		var b bytes.Buffer
		code := run([]string{"version"}, &b, &b)
		version.Commit = old
		if code != 0 || b.String() != commit+"\n" {
			t.Fatal(b.String())
		}
	}
}

func TestResumeHelp(t *testing.T) {
	run := isolatedRun(t)
	var b bytes.Buffer
	code := run([]string{"resume", "--help"}, &b, &b)
	if code != 0 || !strings.Contains(b.String(), "sushisoup resume <owner/repo>#<issue> [--reset-fix-rounds] [--reason <text>]") {
		t.Fatalf("exit=%d: %s", code, b.String())
	}
}

func TestCancelDispatch(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000001"
	valid := []string{"cancel", "--run", id, "--reason", "stopping"}
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"cancel", "--help"}, 0},
		{[]string{"cancel", "--run", id}, 2},
		{[]string{"cancel", "--run", id, "--reason", " \n\u3000"}, 2},
		{[]string{"cancel", "--reason", "stopping"}, 2},
		{[]string{"cancel", "--run=", "--reason", "stopping"}, 2},
		{[]string{"cancel", "--run", "invalid", "--reason", "stopping"}, 2},
		{append(valid, "--repo", "o/r"), 2},
		{append(valid, "--issue", "1"), 2},
		{append(valid, "--config"), 2},
		{append(valid, "o/r#1"), 2},
	} {
		var output bytes.Buffer
		code := runWithEnvironment(tc.args, func() (runtimeenv.Environment, error) {
			t.Fatal("cancel loaded the environment for help or invalid arguments")
			return runtimeenv.Environment{}, nil
		}, &output, &output)
		if code != tc.code || !strings.Contains(output.String(), "sushisoup cancel --run <id> --reason <text> [--config <path>]") {
			t.Errorf("%q: exit=%d output=%s", tc.args, code, output.String())
		}
	}
	var diag bytes.Buffer
	loaded := false
	code := runWithEnvironment(append(valid, "--config", "repos.yml"), func() (runtimeenv.Environment, error) {
		loaded = true
		return runtimeenv.Environment{}, errors.New("fixture stopped before DB access")
	}, &diag, &diag)
	if code != 1 || !loaded {
		t.Fatalf("cancel with --config: exit=%d loaded=%t output=%s", code, loaded, diag.String())
	}
}
