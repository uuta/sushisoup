package initcmd

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"golang.org/x/sys/unix"
)

//go:embed env.template
var envTemplate string

//go:embed herdr.toml.template
var herdrTemplate string

//go:embed repositories.yml.template
var repositoriesTemplate string

func Command(args []string, out, errout io.Writer) int {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(errout)
	force := flags.Bool("force", false, "replace existing configuration and PATH entry")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	// Disable resolution of any env file, even one explicitly set in the shell.
	env, err := runtimeenv.Resolve(os.Getwd, append(os.Environ(), runtimeenv.FileKey+"="), runtimeenv.AccountHome)
	if err == nil {
		err = initialize(env, *force, out, errout)
	}
	if err != nil {
		fmt.Fprintf(errout, "init: %v\n", err)
		return 1
	}
	return 0
}

func initialize(env runtimeenv.Environment, force bool, out, errout io.Writer) error {
	home, err := env.Home()
	if err != nil {
		return err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return err
	}
	path, err := env.Binary()
	if err != nil {
		return err
	}
	binary, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(binary)
	if err != nil {
		return err
	}
	if !executable(binary, info) {
		return errors.New("sushisoup binary must be an executable regular file")
	}
	shell, err := loginShell(env.Get("SHELL"))
	if err != nil {
		return err
	}
	conf, err := pathutil.OpenDirectoryBelow(home, ".config/sushisoup", 0700)
	if err != nil {
		return err
	}
	defer conf.Close()
	if err := unix.Flock(int(conf.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	state, err := pathutil.OpenDirectoryBelow(home, ".local/state/sushisoup", 0700)
	if err != nil {
		return err
	}
	defer state.Close()
	bin, err := pathutil.OpenDirectoryBelow(home, ".local/bin", 0755)
	if err != nil {
		return err
	}
	defer bin.Close()
	for _, template := range []struct{ name, body string }{
		{"env", fmt.Sprintf(envTemplate, randomID(), randomID())},
		{"herdr.toml", fmt.Sprintf(herdrTemplate, strconv.Quote(shell))},
		{"repositories.yml", repositoriesTemplate},
	} {
		if err := writeTemplate(conf, template.name, template.body, force, errout); err != nil {
			return fmt.Errorf("%s: %w", template.name, err)
		}
	}
	if err := linkBinary(bin, binary, info, force, errout); err != nil {
		return fmt.Errorf("PATH entry: %w", err)
	}
	fmt.Fprintln(out, "Edit ~/.config/sushisoup/env and repositories.yml. Add ~/.local/bin to PATH.")
	fmt.Fprintln(out, "Prepare each repository's base checkout, then run sushisoup db migrate, sushisoup doctor, and sushisoup provision-labels.")
	fmt.Fprintln(out, "Use SUSHISOUP_HERDR_SERVER_MODE=external and start sushisoup herdr-server in a separate terminal before running sushisoup up.")
	return nil
}

func randomID() [8]byte {
	var id [8]byte
	rand.Read(id[:])
	return id
}

func executable(path string, info os.FileInfo) bool {
	return info.Mode().IsRegular() && unix.Access(path, unix.X_OK) == nil
}

func loginShell(shell string) (string, error) {
	for _, path := range []string{"/bin/zsh", shell, "/bin/bash", "/bin/sh"} {
		if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsFunc(path, unicode.IsControl) {
			continue
		}
		if info, err := os.Stat(path); err == nil && executable(path, info) {
			return path, nil
		}
	}
	return "", errors.New("no executable login shell found")
}

func writeTemplate(dir *os.File, name, body string, force bool, warnings io.Writer) error {
	fd := int(dir.Fd())
	target := name
	if force {
		target = ".init-" + rand.Text()
	}
	n, err := unix.Openat(fd, target, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if !force && errors.Is(err, unix.EEXIST) {
		var stat unix.Stat_t
		err = unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil && (stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0077 != 0) {
			fmt.Fprintf(warnings, "init: keeping existing %s; use sushisoup init --force to replace it or chmod 600 on a trusted regular file\n", name)
		} else if err == nil && name == "herdr.toml" && pathutil.CheckTrustedFile(dir, name) != nil {
			fmt.Fprintln(warnings, "init: existing herdr.toml has unsafe permissions; use sushisoup init --force to replace it")
		} else if err == nil && name == "env" {
			env, accessErr := pathutil.OpenPrivateFile(dir, name)
			if accessErr != nil {
				fmt.Fprintf(warnings, "init: keeping existing env with unsafe permissions (%v); use sushisoup init --force to replace it\n", accessErr)
			} else {
				env.Close()
				fmt.Fprintln(warnings, "init: keeping existing env; if it is invalid, edit it or run sushisoup init --force to replace it")
			}
		}
		return err
	}
	if err != nil {
		return err
	}
	if force {
		defer unix.Unlinkat(fd, target, 0)
	}
	f := os.NewFile(uintptr(n), filepath.Join(dir.Name(), target))
	err = f.Chmod(0600)
	if err == nil && name == "env" {
		err = pathutil.CheckPrivateFile(f)
	}
	if err == nil {
		_, err = io.WriteString(f, body)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		if !force {
			unix.Unlinkat(fd, target, 0)
		}
		return err
	}
	if force {
		// Rename replaces a symbolic link itself and refuses a directory.
		return unix.Renameat(fd, target, fd, name)
	}
	return nil
}

func linkBinary(dir *os.File, binary string, binaryInfo os.FileInfo, force bool, warnings io.Writer) error {
	const name = "sushisoup"
	if info, err := os.Stat(filepath.Join(dir.Name(), name)); err == nil && os.SameFile(info, binaryInfo) {
		return nil
	}
	fd := int(dir.Fd())
	if err := unix.Symlinkat(binary, fd, name); !errors.Is(err, unix.EEXIST) {
		return err
	}
	if !force {
		fmt.Fprintln(warnings, "init: keeping existing ~/.local/bin/sushisoup; use sushisoup init --force to replace it")
		return nil
	}
	temp := ".init-" + rand.Text()
	if err := unix.Symlinkat(binary, fd, temp); err != nil {
		return err
	}
	defer unix.Unlinkat(fd, temp, 0)
	return unix.Renameat(fd, temp, fd, name)
}
