package gittext

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type LineRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type FileGrowth struct {
	Path       string      `json:"path"`
	Added      *int        `json:"added"`
	Deleted    *int        `json:"deleted"`
	AddedLines []LineRange `json:"added_lines"`
}

type FindingGrowth struct {
	FindingIndex      int    `json:"finding_index"`
	Location          string `json:"location"`
	InRepairAddedCode *bool  `json:"in_repair_added_code"`
}

type RepairGrowth struct {
	Files    []FileGrowth    `json:"files"`
	Added    int             `json:"total_added"`
	Deleted  int             `json:"total_deleted"`
	Findings []FindingGrowth `json:"findings"`
}

var newHunk = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)
var citedRange = regexp.MustCompile(`(?:[\x22\x60]([^\x22\x60\r\n]+?)[\x22\x60]?:|([^\s\x22\x60,;()]+?):)([0-9]+)(?:-([0-9]+))?\b`)

// MeasureRepairGrowth compares the submitted trees. Binary numstat entries
// retain null counts. With zero context, each hunk's new side is all additions.
func MeasureRepairGrowth(ctx context.Context, program string, env []string, tree, first, head string, locations []string) (RepairGrowth, error) {
	git := func(options ...string) (string, error) {
		args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color"}, options...)
		return textContext(ctx, program, env, tree, append(args, first, head, "--")...)
	}
	out := RepairGrowth{Files: []FileGrowth{}, Findings: []FindingGrowth{}}
	stats, err := git("--numstat", "-z")
	if err != nil {
		return out, err
	}
	index := map[string]int{}
	for row := range strings.SplitSeq(strings.TrimSuffix(stats, "\x00"), "\x00") {
		if row == "" {
			continue
		}
		fields := strings.SplitN(row, "\t", 3)
		if len(fields) != 3 {
			return out, fmt.Errorf("invalid repair growth numstat entry")
		}
		file := FileGrowth{Path: fields[2], AddedLines: []LineRange{}}
		if fields[0] != "-" || fields[1] != "-" {
			a, aErr := strconv.Atoi(fields[0])
			d, dErr := strconv.Atoi(fields[1])
			if aErr != nil || dErr != nil {
				return out, fmt.Errorf("invalid repair growth numstat count")
			}
			file.Added, file.Deleted = &a, &d
			out.Added += a
			out.Deleted += d
		}
		index[file.Path] = len(out.Files)
		out.Files = append(out.Files, file)
	}
	patch, err := git("-U0", "--inter-hunk-context=0", "--src-prefix=a/", "--dst-prefix=b/", "--output-indicator-new=+", "--output-indicator-old=-", "--output-indicator-context= ")
	if err != nil {
		return out, err
	}
	path := ""
	header := false
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			path, header = "", true
		case header && strings.HasPrefix(line, "+++ "):
			path = strings.TrimSuffix(strings.TrimPrefix(line, "+++ "), "\t")
			if strings.HasPrefix(path, "\"") {
				path, err = strconv.Unquote(path)
				if err != nil {
					return out, fmt.Errorf("invalid repair growth path: %w", err)
				}
			}
			path = strings.TrimPrefix(path, "b/")
			header = false
		case strings.HasPrefix(line, "@@ "):
			hunk := newHunk.FindStringSubmatch(line)
			if hunk == nil {
				return out, fmt.Errorf("invalid repair growth hunk")
			}
			start, startErr := strconv.Atoi(hunk[1])
			count, countErr := 1, error(nil)
			if hunk[2] != "" {
				count, countErr = strconv.Atoi(hunk[2])
			}
			if startErr != nil || countErr != nil {
				return out, fmt.Errorf("invalid repair growth line range")
			}
			if count == 0 {
				continue
			}
			i, ok := index[path]
			if !ok {
				return out, fmt.Errorf("repair growth patch path %q is missing from numstat", path)
			}
			out.Files[i].AddedLines = append(out.Files[i].AddedLines, LineRange{start, start + count - 1})
		}
	}
	for i, location := range locations {
		out.Findings = append(out.Findings, FindingGrowth{i, location, inAddedLines(location, out.Files, index)})
	}
	return out, nil
}

func inAddedLines(location string, files []FileGrowth, index map[string]int) *bool {
	citation := citedRange.FindStringSubmatch(location)
	if citation == nil {
		return nil
	}
	start, err := strconv.Atoi(citation[3])
	if err != nil || start < 1 {
		return nil
	}
	end := start
	if citation[4] != "" {
		end, err = strconv.Atoi(citation[4])
		if err != nil || end < start {
			return nil
		}
	}
	path := citation[1]
	if path == "" {
		path = citation[2]
	}
	cited := strings.TrimPrefix(path, "./")
	i, exact := index[cited]
	if !exact {
		i = -1
		for j, file := range files {
			if strings.HasSuffix(cited, "/"+file.Path) && (i < 0 || len(file.Path) > len(files[i].Path)) {
				i = j
			}
		}
	}
	if i >= 0 {
		for _, added := range files[i].AddedLines {
			if start <= added.End && added.Start <= end {
				return new(true)
			}
		}
	}
	return new(false)
}
