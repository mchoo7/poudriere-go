package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

// setup_src_conf concatenates files verbatim, with jail overrides last.
func worldConfig(registry, dir, set, jail string) ([]string, error) {
	prefixes := []string{""}
	if set != "" {
		prefixes = append(prefixes, set+"-")
	}
	prefixes = append(prefixes, jail+"-")
	env := []string{"WITH_FAST_DEPEND=yes"}
	for _, pair := range [][2]string{{"make.conf", "__MAKE_CONF"}, {"src.conf", "SRCCONF"}, {"src-env.conf", "SRC_ENV_CONF"}} {
		var data []byte
		for _, prefix := range prefixes {
			b, err := os.ReadFile(filepath.Join(registry, prefix+pair[0]))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			data = append(data, b...)
		}
		path := filepath.Join(dir, pair[0])
		if err := os.WriteFile(path, data, 0600); err != nil {
			return nil, err
		}
		env = append(env, pair[1]+"="+path)
	}
	return env, nil
}

// src= builds use the caller's object tree, but kernel modules and ports
// also need a private copy of the corresponding sources inside the jail.
func stageSource(ctx context.Context, src, mnt, tmp string) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	usr := filepath.Join(mnt, "usr")
	if err = os.MkdirAll(usr, 0755); err != nil {
		return err
	}
	if real, e := filepath.EvalSymlinks(usr); e != nil || real != usr {
		return errors.New("invalid jail usr directory")
	}
	dst := filepath.Join(usr, "src")
	if src == dst {
		return nil
	}
	if src == "/" || strings.HasPrefix(dst, src+"/") || strings.HasPrefix(src, dst+"/") {
		return errors.New("overlapping source and jail directories")
	}
	exclude := filepath.Join(src, ".cpignore")
	if _, err = os.Stat(exclude); os.IsNotExist(err) {
		exclude = filepath.Join(tmp, "exclude")
		err = os.WriteFile(exclude, []byte(".git\n.svn\n"), 0600)
	}
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(usr, ".poudriere-src-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err = freebsd.CloneContents(ctx, src, work, exclude); err != nil {
		return fmt.Errorf("copy sources: %w", err)
	}
	// Rename first so a mounted source tree is never recursively erased.
	old := work + ".old"
	if err = os.Rename(dst, old); os.IsNotExist(err) {
		return os.Rename(work, dst)
	}
	if err != nil {
		return err
	}
	if err = os.Rename(work, dst); err != nil {
		return errors.Join(err, os.Rename(old, dst))
	}
	return os.RemoveAll(old)
}

func validKernel(value string) bool {
	names := strings.Fields(value)
	for _, name := range names {
		if !validName(name) {
			return false
		}
	}
	return len(names) > 0
}

func sourceJail(method string) bool {
	return method == "src" || strings.HasPrefix(method, "src=") || strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn")
}

var releaseVariable = regexp.MustCompile(`(?m)^(REVISION|BRANCH)=["']?([A-Za-z0-9._+-]+)["']?[ \t]*$`)
var releaseNumber = regexp.MustCompile(`(?m)^#define[ \t]+__FreeBSD_version[ \t]+([0-9]+)\b`)

// Read version assignments as data. newvers.sh belongs to the target tree.
func worldMetadata(ctx context.Context, c config.Settings, mnt, method string) (map[string]string, error) {
	src := filepath.Join(mnt, "usr/src")
	info := make(map[string]string)
	v, err := sourceRelease(src)
	if err != nil {
		return nil, err
	}
	if v != "" {
		header, _ := os.ReadFile(filepath.Join(mnt, "usr/include/sys/param.h"))
		if m := releaseNumber.FindSubmatch(header); m != nil {
			v += " " + string(m[1])
		}
		info["version"] = v
	}
	var cmd *exec.Cmd
	switch {
	case strings.HasPrefix(method, "git"):
		cmd = exec.CommandContext(ctx, c.GitCommand, "-C", src, "rev-parse", "--short", "HEAD")
	case strings.HasPrefix(method, "svn"):
		cmd = exec.CommandContext(ctx, c.SVNCommand, "info", "--show-item", "last-changed-revision", src)
	}
	if cmd != nil {
		out, e := cmd.Output()
		if e != nil {
			return nil, e
		}
		rev := strings.TrimSpace(string(out))
		if strings.HasPrefix(method, "svn") {
			rev = "r" + rev
		}
		info["version_vcs"] = rev
	}
	return info, nil
}

func updateSource(ctx context.Context, c config.Settings, f flags, dir, mnt, method, arch string) error {
	src := filepath.Join(mnt, "usr/src")
	target := f.get('t')
	if target != "" && !validBranch(target) {
		return fmt.Errorf("invalid source branch %q", target)
	}
	switch {
	case strings.HasPrefix(method, "git"):
		if err := runTool(ctx, c.GitCommand, "-C", src, "pull", "--rebase"); err != nil {
			return err
		}
		if target != "" {
			// A --depth 1 checkout normally tracks only the initial branch.
			if err := runTool(ctx, c.GitCommand, "-C", src, "fetch", "origin", "refs/heads/"+target+":refs/remotes/origin/"+target); err != nil {
				return err
			}
			if err := runTool(ctx, c.GitCommand, "-C", src, "checkout", target); err != nil {
				return err
			}
		}
		f['b'] = []string{""}
	case strings.HasPrefix(method, "svn"):
		if err := runTool(ctx, c.SVNCommand, "update", src); err != nil {
			return err
		}
		f['b'] = []string{""}
	case method == "src": // early Go registrations kept the path separately
		if path := field(dir, "srcpath"); path != "" {
			src = path
		}
		f['b'] = []string{""}
	default:
		src = strings.TrimPrefix(method, "src=")
	}
	if err := sourceWorld(ctx, c, f, src, mnt, arch); err != nil {
		return err
	}
	meta, err := worldMetadata(ctx, c, mnt, method)
	if err != nil {
		return err
	}
	for key, value := range meta {
		if err = os.WriteFile(filepath.Join(dir, key), []byte(value+"\n"), 0644); err != nil {
			return err
		}
	}
	return nil
}

func sourceRelease(src string) (string, error) {
	data, err := os.ReadFile(filepath.Join(src, "sys/conf/newvers.sh"))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	vars := map[string]string{}
	for _, match := range releaseVariable.FindAllSubmatch(data, -1) {
		vars[string(match[1])] = string(match[2])
	}
	if vars["REVISION"] != "" && vars["BRANCH"] != "" {
		return vars["REVISION"] + "-" + vars["BRANCH"], nil

	}
	return "", nil
}
