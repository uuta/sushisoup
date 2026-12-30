package reviewservice

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func isolatedDependencies(t *testing.T, db Store) (Dependencies, string) {
	t.Helper()
	root := t.TempDir()
	return Dependencies{LookupEnv: func(string) (string, bool) { return "", false }, Environment: []string{}, Paths: func(dir string) (string, string, error) {
		if dir != root {
			t.Fatal("unexpected directory")
		}
		return root, root, nil
	}, Open: func() (Store, store.Identity, error) { return db, store.Identity{Runner: "test", Machine: "test"}, nil }, GH: NewMockGitHub(t), Config: func(string) ([]config.Repository, error) { t.Fatal("unexpected config access"); return nil, nil }, Signals: func() (<-chan os.Signal, func()) { return make(chan os.Signal), func() {} }, Git: filepath.Join(root, "git")}, root
}
func TestStatusIssueParserAndArguments(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		exit, issue int
	}{
		{"Python integer", []string{"status", "--repo", "test/repo", "--issue", "+1_53"}, 0, 153},
		{"invalid integer", []string{"status", "--repo", "test/repo", "--issue", "1.5"}, 2, 0},
		{"missing subcommand", nil, 2, 0}, {"help", []string{"--help"}, 0, 0},
		{"missing status flag", []string{"status", "--repo", "test/repo"}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			if tc.issue != 0 {
				db.EXPECT().ResolveRun(mock.Anything, "", "test/repo", tc.issue).Return(store.LauncherRun{ID: fixtureRunID}, nil).Once()
				db.EXPECT().ReviewRunSnapshot(fixtureRunID).Return(selectedRun(), nil).Once()
				db.EXPECT().ReviewCurrent(fixtureRunID).Return(&store.ReviewExecution{RunID: fixtureRunID, State: "queued"}, nil).Once()
				db.EXPECT().Close().Once()
			}
			d, root := isolatedDependencies(t, db)
			d.Home = func() (string, error) { t.Fatal("status resolved home"); return "", nil }
			d.Paths = func(string) (string, string, error) { t.Fatal("status resolved checkout"); return "", "", nil }
			root = filepath.Join(root, "absent")
			opened := false
			open := d.Open
			d.Open = func() (Store, store.Identity, error) { opened = true; return open() }
			var out, errout bytes.Buffer
			code := Run(tc.args, root, d, &out, &errout)
			if code != tc.exit {
				t.Fatalf("exit=%d issue=%d error=%s", code, tc.issue, errout.String())
			}
			if tc.issue == 0 && opened {
				t.Fatal("accessed store during argument parsing")
			}
		})
	}
}

func TestCommandCannotUseInheritedLiveState(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"HOME", "PATH", "TMPDIR"} {
		t.Setenv(key, root)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runtimeenv.FileKey, "")
	var out, errout bytes.Buffer
	code := Command([]string{"serve", "--config", filepath.Join(root, "config.yml"), "--lock-file", filepath.Join(root, "state", "lock")}, root, runtimeenv.Load, &out, &errout)
	if code != 1 || strings.Contains(errout.String(), "://") {
		t.Fatalf("exit=%d stderr=%q", code, errout.String())
	}
	if _, err := os.Stat(filepath.Join(root, "state", "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup created lock: %v", err)
	}
}

func TestVerificationLaunchFailureAndAbsence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		r       gh.Result
		allowed bool
		error   bool
	}{
		{"missing binary", gh.Result{Code: 127, Err: "could not run gh: executable file not found in PATH"}, false, true},
		{"missing issue", gh.Result{Code: 1, Err: "not found"}, false, false},
		{"404", gh.Result{Code: 1, Err: "HTTP 404"}, false, false},
		{"open", gh.Result{Out: `{"state":"OPEN"}`}, true, false},
		{"closed", gh.Result{Out: `{"state":"CLOSED"}`}, false, false},
		{"empty", gh.Result{}, false, false},
		{"null", gh.Result{Out: `null`}, false, false},
		{"array", gh.Result{Out: `[]`}, false, false},
		{"string", gh.Result{Out: `"OPEN"`}, false, false},
		{"number", gh.Result{Out: `1`}, false, false},
		{"boolean", gh.Result{Out: `true`}, false, false},
		{"malformed", gh.Result{Out: `{`}, false, true},
		{"transient", gh.Result{Code: 124, Err: "timed out"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			github := NewMockGitHub(t)
			github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "test/repo", "--json", "state"}).Return(tc.r).Once()
			w := worker{d: Dependencies{GH: github}}
			allowed, err := w.verify("test/repo", 1)
			if allowed != tc.allowed || (err != nil) != tc.error {
				t.Fatalf("allowed=%t error=%v", allowed, err)
			}
		})
	}
}

func TestLockFileRefusesSecondOwner(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	other, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err = syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second owner: %v", err)
	}
}

func TestCommentFenceAndShellQuote(t *testing.T) {
	body := runnotify.BlockedCommentBody("model ~~~~ reason", fixtureRunID)
	if !strings.Contains(body, "\n~~~~~\nmodel ~~~~ reason\n~~~~~\n") || !strings.Contains(body, "sushisoup resume --run "+fixtureRunID) {
		t.Fatal(body)
	}
}

func TestLensPanicDoesNotHoldDatabaseMutex(t *testing.T) {
	root := t.TempDir()
	tips := filepath.Join(root, "app", "provider_tips")
	if err := os.MkdirAll(tips, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tips, "codex.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	db := NewMockStore(t)
	calls := 0
	db.EXPECT().ReviewCallEvent(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(string, string, string, store.ReviewCall) error {
		calls++
		if calls == 1 {
			panic("injected lens event panic")
		}
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "injected event failure")
	}).Times(3)
	d, _ := isolatedDependencies(t, db)
	profile, err := reviewprotocol.Specification(reviewprotocol.Standard)
	if err != nil {
		t.Fatal(err)
	}
	e := &execution{w: &worker{db: db, serviceCwd: root, tipsCheckout: root, d: d}, profile: profile, request: pyjson.O(), metrics: pyjson.O("model_call_count", 0, "model_calls_by_stage", pyjson.O("floor", 0), "input_bytes_by_lens", pyjson.O()), attempt: 1}
	done := make(chan error, 1)
	go func() {
		done <- e.parallel([]string{"requirements", "correctness", "security"}, pyjson.O(), "prompt", "floor", filepath.Join(root, "schema.json"))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("panic disappeared")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lens panic left the database mutex locked")
	}
}

func TestPublicationInputErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"request missing", &os.PathError{Op: "open", Path: "request.json", Err: os.ErrNotExist}, "saved_result_missing"},
		{"diff disappeared during read", reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, "full.diff"), "saved_result_missing"},
		{"diff unreadable", reviewprotocol.NewError(reviewprotocol.ClassPermissionError, "full.diff"), "saved_result_invalid"},
		{"request is directory", &os.PathError{Op: "read", Path: "request.json", Err: syscall.EISDIR}, "saved_result_invalid"},
		{"diff IO failure", reviewprotocol.NewError(reviewprotocol.ClassOSError, "read failed"), "saved_result_invalid"},
		{"request invalid JSON", reviewprotocol.NewError(reviewprotocol.ClassJSONDecodeError, "bad JSON"), "saved_result_invalid"},
		{"request invalid UTF8", reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "bad UTF8"), "saved_result_invalid"},
		{"request invalid", reviewprotocol.NewError(reviewprotocol.ClassValueError, "bad request"), "saved_result_invalid"},
		{"missing diff artifact", executionError(reviewprotocol.CodeDiffArtifactMissing), "diff_artifact_missing"},
		{"invalid diff artifact", executionError(reviewprotocol.CodeDiffArtifactInvalid), "diff_artifact_invalid"},
		{"other exception", reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "unchanged"), "RuntimeError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := publicationInputError(tc.err)
			if code := errorCode(got); code != tc.want {
				t.Fatalf("got %s, want %s", code, tc.want)
			}
			if tc.want != "saved_result_missing" && tc.want != "saved_result_invalid" && got != tc.err {
				t.Fatal("changed exception outside Python's caught classes")
			}
		})
	}
}

const fixtureRunID = "11111111-1111-4111-8111-111111111177"
