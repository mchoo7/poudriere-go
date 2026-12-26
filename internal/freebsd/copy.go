package freebsd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// On FreeBSD kern.proc.pathname can disappear after an in-place upgrade.
// Capture the running executable before any long-lived builders start.
var runningPath, runningPathErr = os.Executable()

// CopyTree creates a private copy of one filesystem, preserving hard links
// within the tree (notably /rescue) without linking to the template.
func CopyTree(ctx context.Context, src, dst string) error {
	base, err := realDir(src)
	if err != nil {
		return err
	}
	parent, err := realDir(filepath.Dir(dst))
	if err != nil {
		return err
	}
	if parent == base || strings.HasPrefix(parent, base+"/") {
		return errors.New("copy destination is inside source")
	}
	if err = os.Mkdir(dst, 0755); err != nil {
		return err
	}
	return CloneContents(ctx, base, dst, "")
}

// CloneContents populates a private jail root or source staging directory.
// Use the original non-deleting clone flags. The caller owns the destination
// and replaces the previous source tree only once copying has succeeded.
func CloneContents(ctx context.Context, src, dst, exclude string) error {
	base, err := realDir(src)
	if err != nil {
		return err
	}
	target, err := realDir(dst)
	if err != nil || target != dst {
		return fmt.Errorf("invalid clone destination %q", dst)
	}
	if target == base || strings.HasPrefix(target, base+"/") || strings.HasPrefix(base, target+"/") {
		return errors.New("overlapping clone directories")
	}
	exe, err := runningPath, runningPathErr
	if err != nil {
		return err
	}
	return cpdup(ctx, cpdupPath(exe, os.Getenv("PATH")), base, target, exclude)
}

// Match src/bin/poudriere.in without changing PATH for concurrent workers
// or unrelated commands. Source builds put cpdup next to poudriere.
func cpdupPath(exe, inherited string) string {
	dir := filepath.Dir(exe)
	switch filepath.Base(dir) {
	case "bin", "sbin":
		dir = filepath.Join(filepath.Dir(dir), "libexec", "poudriere")
	}
	return dir + ":/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin:" + inherited
}

func cpdup(ctx context.Context, path, base, target, exclude string) error {
	// exec.CommandContext resolves names before Cmd.Env is set. Look up
	// cpdup in the child's search path, skipping working-directory entries.
	var program string
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p, err := exec.LookPath(filepath.Join(dir, "cpdup")); err == nil {
			program = p
			break
		}
	}
	if program == "" {
		return &exec.Error{Name: "cpdup", Err: exec.ErrNotFound}
	}
	// Only absolute local paths may be passed to cpdup. It treats a colon
	// before the first slash as a remote host separator.
	args := []string{"-i0", "-o"}
	if exclude != "" {
		file, err := filepath.Abs(exclude)
		if err != nil {
			return err
		}
		if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("invalid cpdup exclusion file %q", file)
		}
		if file == filepath.Join(base, ".cpignore") {
			// -x picks up nested per-directory exclusions as well.
			args = append(args, "-x")
		} else {
			args = append(args, "-X", file)
		}
	}
	cmd := exec.CommandContext(ctx, program, append(args, base, target)...)
	cmd.Env = []string{"PATH=" + path}
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cpdup %s to %s: %w", base, target, err)
	}
	return nil
}

// CopyContents uses base-system tar for image operations. In particular
// image -X expects tar's exclusion semantics.
func CopyContents(ctx context.Context, base, dst, exclude string) error {
	args := []string{"-cf", "-", "--one-file-system"}
	if exclude != "" {
		args = append(args, "-X", exclude)
	}
	input := exec.CommandContext(ctx, "/usr/bin/tar", append(args, "-C", base, ".")...)
	output := exec.CommandContext(ctx, "/usr/bin/tar", "-xpf", "-", "-C", dst)
	input.Stderr, output.Stderr = os.Stderr, os.Stderr
	input.Env = []string{"PATH=/bin:/usr/bin:/sbin:/usr/sbin"}
	output.Env = input.Env
	pipe, err := input.StdoutPipe()
	if err != nil {
		return err
	}
	defer pipe.Close()
	output.Stdin = pipe
	if err = input.Start(); err != nil {
		return err
	}
	err = output.Run()
	pipe.Close()
	if err = errors.Join(err, input.Wait()); err != nil {
		return fmt.Errorf("copy %s to %s: %w", base, dst, err)
	}
	return nil
}
