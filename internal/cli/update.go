package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"poudriere/internal/freebsd"
)

var releaseTarget = regexp.MustCompile(`^[0-9]+\.[0-9]+-(RELEASE|BETA[0-9]+|RC[0-9]+)(-p[0-9]+)?$`)

func autoUpdateRelease(method, version string) bool {
	return (method == "http" || method == "ftp" || method == "ftp-archive") && strings.Contains(version, "-RELEASE")
}

// freebsd-update uses a symlink named after the newline-terminated
// basedir as its transaction marker. Upgrades can pause after installing
// the kernel and again before deleting libraries from the old world.
func updateRelease(ctx context.Context, dir, mnt, version, arch, target string) error {
	if target != "" && !releaseTarget.MatchString(target) {
		return fmt.Errorf("unsupported release target %q", target)
	}
	if !filepath.IsAbs(mnt) || mnt == "/" || strings.ContainsAny(mnt, " \t\r\n") {
		return errors.New("invalid freebsd-update basedir")
	}
	work := filepath.Join(mnt, "var/db/freebsd-update")
	root, err := os.OpenRoot(mnt)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.MkdirAll("var/db/freebsd-update", 0700); err != nil {
		return err
	}
	if path, e := filepath.EvalSymlinks(work); e != nil || path != work {
		return errors.New("unexpected freebsd-update working directory")
	}
	pending := filepath.Join(work, fmt.Sprintf("%x-install", sha256.Sum256([]byte(mnt+"\n"))))
	version, _, _ = strings.Cut(version, " ")
	machine, cpu := freebsd.Arch(arch)
	args := []string{"--not-running-from-cron", "-b", mnt, "-d", work, "-f", filepath.Join(mnt, "etc/freebsd-update.conf"), "--currently-running", version}
	run := func(action ...string) error {
		cmd := exec.CommandContext(ctx, "/usr/sbin/freebsd-update", append(slices.Clone(args), action...)...)
		cmd.Env = append(os.Environ(), "PAGER=/bin/cat", "UNAME_m="+machine, "UNAME_p="+cpu, "UNAME_r="+version)
		cmd.Stdin = strings.NewReader(strings.Repeat("y\n", 1024))
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.WaitDelay = 5 * time.Second
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("freebsd-update %s: %w", strings.Join(action, " "), err)
		}
		return nil
	}
	if err := applyUpdate(target, pending, run); err != nil {
		return err
	}
	if target != "" {
		return os.WriteFile(filepath.Join(dir, "version"), []byte(target+"\n"), 0644)
	}
	return nil
}

func applyUpdate(target, pending string, run func(...string) error) error {
	steps := 1
	if target == "" {
		if err := run("fetch"); err != nil {
			return err
		}
	} else {
		if err := run("-r", target, "upgrade", "install"); err != nil {
			return err
		}
		steps = 2
	}
	for {
		st, err := os.Lstat(pending)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("unexpected update marker %s", pending)
		}
		if steps == 0 {
			return errors.New("freebsd-update did not complete the installation")
		}
		if err = run("install"); err != nil {
			return err
		}
		steps--
	}
}
