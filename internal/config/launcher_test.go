package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaxActiveRuns(t *testing.T) {
	for _, tt := range []struct {
		raw     string
		want    int
		invalid bool
	}{
		{"{}", 1, false}, {"{\"max_active_runs\":4}", 4, false},
		{"{\"max_active_runs\":null}", 0, true}, {"{\"max_active_runs\":true}", 0, true},
		{"{\"max_active_runs\":1.0}", 0, true}, {"{\"max_active_runs\":\"2\"}", 0, true},
		{"{\"max_active_runs\":0}", 0, true}, {"{\"max_active_runs\":-1}", 0, true},
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if e := os.WriteFile(path, []byte(tt.raw), 0600); e != nil {
			t.Fatal(e)
		}
		got, e := LoadMaxActiveRuns(path)
		if (e != nil) != tt.invalid || got != tt.want {
			t.Errorf("%s: %d,%v", tt.raw, got, e)
		}
		if e != nil && !strings.HasPrefix(e.Error(), "max_active_runs must be an integer >= 1, got ") {
			t.Fatal(e)
		}
	}
}
func TestFullRepositoriesShareValidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(p, []byte("{\"repositories\":[{\"full_name\":\"o/r\",\"workspace_root\":\"/workspace/\",\"default_branch\":\"main\",\"main_checkout_path\":\" /elsewhere \"},{\"full_name\":\"o/off\",\"workspace_root\":\"/off\",\"default_branch\":\"main\",\"enabled\":false}]}"), 0600)
	full, e := LoadRepositories(p)
	if e != nil {
		t.Fatal(e)
	}
	names, e := Load(p)
	if e != nil || len(names) != 1 || names[0] != "o/r" || len(full) != 2 || full[1].Enabled || full[0].ShortName() != "r" || full[0].MainCheckout() != "/elsewhere" || full[0].Worktree(1) != "/workspace/.worktrees/1" {
		t.Fatalf("%+v %q %v", full, names, e)
	}
}
