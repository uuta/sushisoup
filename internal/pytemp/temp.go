// Package pytemp shares Python's usable temporary-directory search between
// self-update (per call) and the long-running reviewer (cached per process).
package pytemp

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

func New(preferred string, lookup func(string) string, cwd, prefix string) (string, error) {
	create := func(dir string) (string, error) {
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		return os.MkdirTemp(absolute, prefix)
	}
	if preferred != "" {
		if created, err := create(preferred); err == nil {
			return created, nil
		}
	}
	var candidates []string
	if lookup != nil {
		candidates = append(candidates, lookup("TEMP"), lookup("TMP"))
	}
	candidates = append(candidates, "/tmp", "/var/tmp", "/usr/tmp", cwd)
	var last error = errors.New("no usable temporary directory")
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		created, err := create(dir)
		if err == nil {
			return created, nil
		}
		last = err
	}
	return "", last
}

type Cache struct {
	mu        sync.Mutex
	directory string
}

// New caches only a successful choice. Once chosen it never falls back again,
// even if the directory's usability or TMPDIR changes during the service run.
func (c *Cache) New(lookup func(string) string, cwd, prefix string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.directory != "" {
		return os.MkdirTemp(c.directory, prefix)
	}
	preferred := ""
	if lookup != nil {
		preferred = lookup("TMPDIR")
	}
	created, err := New(preferred, lookup, cwd, prefix)
	if err == nil {
		c.directory = filepath.Dir(created)
	}
	return created, err
}
