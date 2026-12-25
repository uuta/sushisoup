package slicer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type sliceTarget struct {
	name, resolved string
	info           fs.FileInfo
}

var errUnsafeTarget = errors.New("target must resolve inside the checkout and outside .git")

func resolveTarget(root *os.Root, name string) (sliceTarget, error) {
	target := sliceTarget{name: name}
	if !validPath(name) {
		return target, errUnsafeTarget
	}
	// Resolve with root-relative lookups. Inspect each symlink explicitly
	// because os.Root permits links to the checkout's own Git metadata.
	var components []string
	pending := strings.Split(name, "/")
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch {
		case part == "" || part == ".":
			continue
		case strings.EqualFold(part, ".git"):
			return target, errUnsafeTarget
		case part == "..":
			if len(components) == 0 {
				return target, errUnsafeTarget
			}
			components = components[:len(components)-1]
			continue
		}
		components = append(components, part)
		current := strings.Join(components, "/")
		info, err := root.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			// A future path is valid below the existing, resolved prefix.
			// Continue resolving the spelling in case a link target included ..
			continue
		}
		if err != nil {
			return target, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		links++
		if links > 40 {
			return target, errUnsafeTarget
		}
		link, err := root.Readlink(current)
		if err != nil {
			return target, err
		}
		components = components[:len(components)-1]
		if filepath.IsAbs(link) {
			prefix := filepath.Clean(root.Name()) + string(filepath.Separator)
			if link == filepath.Clean(root.Name()) {
				link = "."
			} else if relative, inside := strings.CutPrefix(link, prefix); inside {
				link = relative
			} else {
				return target, errUnsafeTarget
			}
			components = nil
		}
		pending = append(strings.Split(filepath.ToSlash(link), "/"), pending...)
	}
	target.resolved = strings.Join(components, "/")
	if !validPath(target.resolved) {
		return target, errUnsafeTarget
	}
	info, err := root.Lstat(target.resolved)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return target, err
	}
	target.info = info
	return target, nil
}

func pathsOverlap(a, b sliceTarget, fold bool) bool {
	return pathPrefixOverlap(a.name, b.name, fold) || pathPrefixOverlap(a.resolved, b.resolved, fold) ||
		a.info != nil && b.info != nil && os.SameFile(a.info, b.info)
}

func pathPrefixOverlap(a, b string, fold bool) bool {
	if a == "" || b == "" {
		return false
	}
	left, right := strings.Split(a, "/"), strings.Split(b, "/")
	for i := range min(len(left), len(right)) {
		if left[i] != right[i] && (!fold || !strings.EqualFold(left[i], right[i])) {
			return false
		}
	}
	return true
}

func foldedCheckout(checkout *os.Root) bool {
	// .git exists in a configured checkout, including linked worktrees.
	dotGit, err := checkout.Lstat(".git")
	upper, upperErr := checkout.Lstat(".GIT")
	return err == nil && upperErr == nil && os.SameFile(dotGit, upper)
}
