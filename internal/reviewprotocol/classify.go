package reviewprotocol

import (
	"crypto/sha256"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

func RequiresEngineerFollowup(status, blocker any) bool {
	return status == "fix_required" || status == "blocked" && blocker == "verification"
}

func HasCommandEvidence(value any) bool {
	o, ok := value.(*pyjson.Object)
	if !ok || o == nil {
		return false
	}
	c, cOK := o.Get("commands").([]any)
	outcomes := o.Get("outcomes")
	if !cOK || len(c) == 0 {
		return false
	}
	if outcomes == nil {
		for _, v := range c {
			r, ok := v.(*pyjson.Object)
			if !ok || !nonempty(r.Get("command")) || !nonempty(r.Get("outcome")) {
				return false
			}
		}
		return true
	}
	r, ok := outcomes.([]any)
	if !ok || len(r) != len(c) {
		return false
	}
	for _, v := range append(append([]any{}, c...), r...) {
		if !nonempty(v) {
			return false
		}
	}
	return true
}

// Python re.I's additional literal members were generated from the runner
// venv over every code point: i gains İ/ı, k gains K, s gains ſ.
func CaseLetter(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + 32
	}
	switch r {
	case 'İ', 'ı':
		return 'i'
	case 'K':
		return 'k'
	case 'ſ':
		return 's'
	}
	return r
}
func Sensitive(text string) bool {
	r := []rune(strings.NewReplacer("_", " ", ".", " ", "/", " ", "-", " ").Replace(text))
	words := strings.Fields("auth* permission* security access+control secret* credential* token* password* billing payment* invoice* migrat* schema* dependenc* requirements lock* concurren* thread* async* network* socket* http* deploy* install* launchd runner orchestrat* review* watcher* workflow* prompt* agents claude codex operat* runbook* config* docker* makefile mise database* postgres* sqlite* sql db ci github gitlab noqa pylint ruff pragma coverage doctest fmt coding encoding")
	for start := 0; start < len(r); start++ {
		if start > 0 && pytext.Word(r[start-1]) {
			continue
		}
		for _, word := range words {
			star := strings.HasSuffix(word, "*")
			word = strings.TrimSuffix(word, "*")
			i := start
			matches := true
			for _, c := range word {
				if c == '+' {
					if i == len(r) || !pytext.Space(r[i]) {
						matches = false
						break
					}
					for i < len(r) && pytext.Space(r[i]) {
						i++
					}
					continue
				}
				if i == len(r) || CaseLetter(r[i]) != c {
					matches = false
					break
				}
				i++
			}
			if !matches {
				continue
			}
			if star {
				for i < len(r) && pytext.Word(r[i]) {
					i++
				}
			}
			if i == len(r) || !pytext.Word(r[i]) {
				return true
			}
		}
	}
	return false
}

var inspectable = strings.Fields(".py .js .jsx .ts .tsx .go .rs .java .kt .swift .dart .rb .c .h .cpp .cs .css .html .vue .svelte .md .txt")
var asciiPath = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// Classify uses the same dictionaries as dataclasses.asdict(DiffSnapshot).
func Classify(snapshots []*pyjson.Object, sticky, missing, specialist bool) *pyjson.Object {
	reason := ""
	measurements := []any{}
	for _, s := range snapshots {
		diff := s.Get("diff").(string)
		measurements = append(measurements, pyjson.O("base_sha", s.Get("base"), "head_sha", s.Get("head"), "diff_sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(diff))), "bytes", len(diff), "files", len(array(s.Get("files"))), "lines", numberValue(s.Get("added"))+numberValue(s.Get("deleted"))))
	}
	if sticky {
		reason = "repair lineage already used or required standard"
	} else if missing || specialist {
		reason = "required verification/specialist evidence needs standard review"
	} else if len(snapshots) != 2 {
		reason = "complete cumulative and repair diffs unavailable"
	} else {
		for _, s := range snapshots {
			files := array(s.Get("files"))
			added, deleted := numberValue(s.Get("added")), numberValue(s.Get("deleted"))
			if added < 0 || deleted < 0 || len(files) > 3 || added+deleted > 80 || len(s.Get("diff").(string)) > 16*1024 {
				reason = "diff exceeds lightweight bounds or is not textual"
				break
			}
			for _, v := range files {
				f := v.(*pyjson.Object)
				name := f.Get("path").(string)
				bad := !asciiPath.MatchString(name) || strings.HasPrefix(name, "/")
				for _, part := range strings.Split(name, "/") {
					if part != "." && strings.HasPrefix(part, ".") {
						bad = true
					}
				}
				if bad || !member(f.Get("status"), "A", "M", "D") || !member(f.Get("old_mode"), "000000", "100644") || !member(f.Get("new_mode"), "000000", "100644") || f.Get("status") == "M" && f.Get("old_mode") != f.Get("new_mode") {
					reason = "unsupported path, mode, rename/copy or object type"
					break
				}
				before, after := f.Get("before").(string), f.Get("after").(string)
				suffix := strings.ToLower(path.Ext(name))
				known := false
				for _, ext := range inspectable {
					if ext == suffix {
						known = true
					}
				}
				if max(len(before), len(after)) > 64*1024 || Sensitive(name+"\n"+before+"\n"+after) || !known || strings.ContainsRune(before+after, 0) {
					reason = "sensitive or unclassified changed content/context"
					break
				}
			}
			if reason != "" {
				break
			}
		}
	}
	if reason == "" {
		nonempty := false
		for _, s := range snapshots {
			if len(array(s.Get("files"))) > 0 {
				nonempty = true
			}
		}
		if !nonempty {
			reason = "empty candidate cannot establish lightweight eligibility"
		}
	}
	profile := Standard
	if reason == "" {
		profile = Lightweight
		reason = "hard checks passed; PM must establish low risk and sufficient evidence"
	}
	return pyjson.O("profile", profile, "reason", reason, "measurements", measurements)
}

func numberValue(value any) int {
	n, _ := integer(value)
	if n == nil {
		return 0
	}
	return int(n.Int64())
}
