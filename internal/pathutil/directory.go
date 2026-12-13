package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenDirectoryBelow creates missing directories and sets the final mode.
// Existing parents must be owned by this user and protected against writes.
func OpenDirectoryBelow(home, relative string, mode uint32) (*os.File, error) {
	return openDirectoryBelow(home, relative, mode, true)
}

// OpenTrustedDirectory validates the private configuration directory without
// creating or modifying it.
func OpenTrustedDirectory(home, relative string) (*os.File, error) {
	return openDirectoryBelow(home, relative, 0, false)
}

func openDirectoryBelow(home, relative string, mode uint32, create bool) (*os.File, error) {
	f, err := os.Open(home)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(relative, "/")
	for i, part := range parts {
		fd := int(f.Fd())
		if err = checkOwned(fd, f.Name(), 0022); err != nil {
			f.Close()
			return nil, err
		}
		path := filepath.Join(f.Name(), part)
		if create {
			if err = unix.Mkdirat(fd, part, mode); err != nil && !errors.Is(err, unix.EEXIST) {
				f.Close()
				return nil, &os.PathError{Op: "mkdir", Path: path, Err: err}
			}
		}
		next, err := openDirectoryAt(fd, part, path, i < len(parts)-1)
		f.Close()
		if err != nil {
			return nil, err
		}
		f = os.NewFile(uintptr(next), path)
	}
	var reject uint16 = 0022
	if create {
		// The trusted parent prevents another account from replacing this
		// directory while we tighten its permissions.
		reject = 0
	}
	err = checkOwned(int(f.Fd()), f.Name(), reject)
	if err == nil && create {
		err = f.Chmod(os.FileMode(mode))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func openDirectoryAt(parent int, part, path string, intermediate bool) (int, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	followLink := false
	if intermediate {
		var info unix.Stat_t
		if err := unix.Fstatat(parent, part, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return -1, &os.PathError{Op: "stat directory", Path: path, Err: err}
		}
		followLink = info.Mode&unix.S_IFMT == unix.S_IFLNK
		if followLink && int(info.Uid) != os.Geteuid() {
			return -1, fmt.Errorf("intermediate symlink %s must be owned by the runner", path)
		}
	}
	if followLink {
		// The caller has checked the containing directory and will check the
		// opened target descriptor before using it to resolve the next segment.
		flags &^= unix.O_NOFOLLOW
	}
	fd, err := unix.Openat(parent, part, flags, 0)
	if followLink && errors.Is(err, unix.ENOENT) {
		// Default env discovery skips missing directories, but a dangling
		// intermediate link is an invalid configuration.
		return -1, fmt.Errorf("intermediate symlink %s has a missing target", path)
	}
	if err != nil {
		return -1, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	return fd, nil
}

func checkOwned(fd int, name string, reject uint16) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return &os.PathError{Op: "stat", Path: name, Err: err}
	}
	if int(info.Uid) != os.Geteuid() || uint16(info.Mode)&reject != 0 {
		return fmt.Errorf("%s must be owned by the runner and protected against group or other writes", name)
	}
	return checkACL(fd, name, false)
}

// CheckTrustedFile rejects links and writable or foreign files in a trusted directory.
func CheckTrustedFile(dir *os.File, name string) error {
	f, err := openTrustedFile(dir, name, false)
	if err != nil {
		return err
	}
	return f.Close()
}

// OpenPrivateFile validates permissions and returns the very descriptor that
// was checked. A private file must exclude other accounts even under a
// searchable ancestor.
func OpenPrivateFile(dir *os.File, name string) (*os.File, error) {
	return openTrustedFile(dir, name, true)
}

// CheckPrivateFile verifies a newly created private file before writing data.
func CheckPrivateFile(file *os.File) error {
	return checkFile(int(file.Fd()), file.Name(), true)
}

func openTrustedFile(dir *os.File, name string, private bool) (*os.File, error) {
	path := filepath.Join(dir.Name(), name)
	var info unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%s must be a regular file", path)
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if err = checkFile(fd, path, private); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func checkFile(fd int, path string, private bool) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || int(info.Uid) != os.Geteuid() || info.Mode&0022 != 0 && !private {
		return fmt.Errorf("%s must be a regular file owned by the runner and protected against group or other writes", path)
	}
	if private && info.Mode&0077 != 0 {
		return fmt.Errorf("%s has group or other permissions; run chmod 600 on the file", path)
	}
	return checkACL(fd, path, private)
}
