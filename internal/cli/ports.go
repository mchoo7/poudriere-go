package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func (a treeCommand) portsAction(ctx context.Context) (int, error) {
	switch a.action {
	case 'c':
		if _, err := os.Lstat(a.dir); !os.IsNotExist(err) {
			return terminal(a.settings.Colors).diagnostic(2, a.op, "ports tree already exists: "+a.name, false)
		}
		if a.remote {
			return forward(ctx, a.settings, a.kind, a.args, false)
		}
		return a.createPorts(ctx)
	case 'd':
		return a.withTree(ctx, a.deleteTree)
	case 'u':
		return a.withTree(ctx, a.updatePorts)
	}
	return usageError("ports", nil)
}

func (a treeCommand) updatePorts(ctx context.Context, mnt, method string) (int, error) {
	c, o, name := a.settings, a.options, a.name
	var err error
	switch {
	case method == "null" || method == "none":
		message(time.Now(), "Not updating portstree %q with method %s", name, method)
	case strings.HasPrefix(method, "git"):
		err = runTool(ctx, c.GitCommand, "-C", mnt, "pull", "--ff-only")
	case strings.HasPrefix(method, "svn"):
		err = runTool(ctx, c.SVNCommand, "update", mnt)
	case method == "portsnap":
		err = runTool(ctx, "portsnap", "-p", mnt, "fetch", "update")
	default:
		return 1, fmt.Errorf("cannot update method %q in place", method)
	}
	if err == nil {
		err = a.touch()
	}
	if err == nil {
		err = buildOptions{Options: o}.hooks(ctx, c, "")("ports_update", 0, "done")
	}
	return result(err)
}

func (a treeCommand) createPorts(ctx context.Context) (int, error) {
	start := time.Now()
	f, c := a.flags, a.settings
	method := treeMethod(f, "git+https")
	if method == "none" {
		method = "null"
	}
	mnt := f.get('M')
	if method == "null" {
		if mnt == "" {
			return 1, errors.New("-m null requires -M to specify the existing ports tree")
		}
		if mnt == "/" {
			return terminal(c.Colors).diagnostic(1, "ports create", "cannot use / for -M", false)
		}
		if f.has('F') {
			return terminal(c.Colors).diagnostic(1, "ports create", "cannot use -F with -m null", false)
		}
	}
	return a.createTree(ctx, start, method, map[string]string{})
}
