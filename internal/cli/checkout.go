package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"poudriere/internal/config"
)

func sourceMethod(method, url string) string {
	kind, _, _ := strings.Cut(method, "+")
	protocol, _, explicit := strings.Cut(url, "://")
	if !explicit {
		if filepath.IsAbs(url) {
			protocol = "file"
		} else if strings.Contains(url, ":") {
			protocol = "ssh"
		} else {
			return method
		}
	}
	if protocol == kind {
		return kind
	}
	if protocol == "svn+ssh" {
		return protocol
	}
	return kind + "+" + protocol
}

func sourceURL(c config.Settings, method, override string, jail bool) (string, error) {
	kind, protocol, ok := strings.Cut(method, "+")
	if !ok {
		protocol = kind
	}
	if protocol == "ssh" && kind == "svn" {
		protocol = "svn+ssh"
	}
	switch protocol {
	case "http", "https", "ssh", "svn+ssh", "file", "git", "svn":
	default:
		return "", fmt.Errorf("unknown source method %q", method)
	}
	if override != "" {
		return override, nil
	}
	host := c.GitPortsURL
	if jail {
		host = c.GitBaseURL
	}
	if kind == "svn" {
		host = strings.TrimSuffix(c.SVNHost, "/")
		if jail {
			host += "/base"
		} else {
			host += "/ports"
		}
	}
	if strings.Contains(host, "://") {
		return host, nil
	}
	if protocol == "ssh" && strings.HasPrefix(host, "git.FreeBSD.org/") && c.GitSSHUser != "" {
		host = c.GitSSHUser + "@" + host
	}
	return protocol + "://" + host, nil
}

func checkout(ctx context.Context, c config.Settings, f flags, method, branch, dest string, jail bool) error {
	if method == "portsnap" {
		return runTool(ctx, "portsnap", "-p", dest, "fetch", "extract")
	}
	url, err := sourceURL(c, method, f.get('U'), jail)
	if err != nil {
		return err
	}
	switch strings.Split(method, "+")[0] {
	case "git":
		args := []string{"clone"}
		if !f.has('D') {
			args = append(args, "--depth", "1")
		}
		if branch != "" {
			args = append(args, "-b", branch)
		}
		return runTool(ctx, c.GitCommand, append(args, "--", url, dest)...)
	case "svn":
		args := []string{"checkout"}
		if c.PreserveTimestamp {
			args = append(args, "--config-option", "config:miscellany:use-commit-times=yes")
		}
		if branch == "" {
			branch = "head"
		}
		if branch != "none" {
			url = strings.TrimSuffix(url, "/") + "/" + branch
		}
		return runTool(ctx, c.SVNCommand, append(args, "--", url, dest)...)
	}
	return fmt.Errorf("unknown checkout method %q", method)
}
