package gh

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestExitedProgramWithChildPipeKeepsExitStatus(t *testing.T) {
	oldTimeout, oldWaitDelay := Timeout, WaitDelay
	t.Cleanup(func() { Timeout, WaitDelay = oldTimeout, oldWaitDelay })
	Timeout, WaitDelay = 15*time.Second, 10*time.Millisecond
	for _, code := range []string{"0", "3"} {
		t.Run(code, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "gh"), []byte("#!/bin/sh\nprintf ok\n(/bin/sleep 3) &\nexit "+code+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root)
			r := execute(t.Context(), []string{"issue", "list"}, nil)
			if fmt.Sprint(r.Code) != code || r.Out != "ok" || strings.Contains(r.Err, "could not run") {
				t.Fatalf("exit=%s result=%+v", code, r)
			}
		})
	}
}

func TestLauncherFallback(t *testing.T) {
	for _, shape := range []string{"list", "enterprise", "view", "timeout"} {
		t.Run(shape, func(t *testing.T) {
			args := []string{"issue", "list", "--repo", "o/r", "--label", "status:ready", "--state", "open", "--json", "number,title,url,labels,body", "--limit", "50"}
			want := []string{"api", "--method", "GET", "repos/o/r/issues", "--paginate", "--slurp", "-f", "per_page=100", "-f", "state=open", "-f", "labels=status:ready"}
			if shape == "enterprise" {
				args[3] = "enterprise.example/o/r"
				want = append([]string{"api", "--hostname", "enterprise.example"}, want[1:]...)
			}
			if shape == "view" {
				args = []string{"issue", "view", "1", "--repo", "o/r", "--json", "number,title,url,labels,state,body"}
				want = []string{"api", "--method", "GET", "repos/o/r/issues/1"}
			}
			calls := 0
			result := run(args, func(argv []string) Result {
				calls++
				if calls == 1 {
					return Result{Code: 1, Err: "GraphQL rate limit"}
				}
				if !reflect.DeepEqual(argv, want) {
					t.Fatalf("fallback argv: %q", argv)
				}
				if shape == "timeout" {
					return Result{Code: 124, Err: "fallback timeout"}
				}
				row := "{\"number\":1,\"title\":\"title\",\"html_url\":\"url\",\"state\":\"open\",\"labels\":[],\"body\":null}"
				if shape == "view" {
					return Result{Out: row}
				}
				rows := []string{"{\"pull_request\":{}}"}
				for i := 0; i < 51; i++ {
					rows = append(rows, strings.Replace(row, "\"number\":1", fmt.Sprintf("\"number\":%d", i+1), 1))
				}
				return Result{Out: "[[" + strings.Join(rows, ",") + "]]"}
			})
			if calls != 2 {
				t.Fatalf("calls=%d", calls)
			}
			if shape == "timeout" {
				if result.Code != 124 || result.Err != "timed out after 30s: gh "+strings.Join(args, " ") {
					t.Fatal(result)
				}
				return
			}
			if result.Code != 0 || !strings.Contains(result.Out, "\"body\":\"\"") || strings.Contains(result.Out, "pull_request") || strings.Contains(result.Out, "\"number\":51") {
				t.Fatalf("%+v", result)
			}
			if shape == "view" && !strings.Contains(result.Out, "\"state\":\"OPEN\"") {
				t.Fatal(result)
			}
		})
	}
}

func TestFallback(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
		want       int
	}{
		{"ok", `{"html_url":"https://github.com/o/r/issues/1","state":"open","labels":[]}`, 0, 0},
		{"malformed", "{", 0, 1}, {"invalid", "{}", 0, 1}, {"pr", `{"pull_request":{}}`, 0, 1}, {"failure", "", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}, func(args []string) Result {
				calls++
				if calls == 1 {
					return Result{Code: 1, Err: "GraphQL rate limit exceeded"}
				}
				if !reflect.DeepEqual(args, []string{"api", "--method", "GET", "repos/o/r/issues/1"}) {
					t.Fatal(args)
				}
				return Result{Out: tc.body, Code: tc.code}
			})
			if r.Code != tc.want || calls != 2 {
				t.Fatalf("%+v calls=%d", r, calls)
			}
		})
	}
}
func TestNoFallbackForEditOrOtherError(t *testing.T) {
	for _, args := range [][]string{{"issue", "edit", "1"}, {"issue", "view", "1", "--repo", "o/r", "--json", "labels"}} {
		calls := 0
		run(args, func([]string) Result { calls++; return Result{Code: 1, Err: "offline"} })
		if calls != 1 {
			t.Fatal(calls)
		}
	}
}
