package freebsd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// DistinfoFiles runs the trusted ports tree's makefiles on the host like
// distclean. A slave port can use a master's file, and each flavor may
// select a different one. Complete every query before deleting anything.
func DistinfoFiles(ctx context.Context, src string, origins []string, jobs int, building bool) ([]string, error) {
	conf, err := os.CreateTemp("", "poudriere-make.conf.")
	if err != nil {
		return nil, err
	}
	defer os.Remove(conf.Name())
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin:/usr/local/sbin", "PORTSDIR=" + src, "__MAKE_CONF=" + conf.Name(), "MAKE_OBJDIR_CHECK_WRITABLE=0"}
	if building {
		env = append(env, "PACKAGE_BUILDING=yes")
		_, err = conf.WriteString("BATCH=yes\nPACKAGE_BUILDING=yes\nPACKAGE_BUILDING_FLAVORS=yes\n")
	}
	if e := conf.Close(); err != nil {
		return nil, err
	} else if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	query := func(origin, flavor, key string) (string, error) {
		dir := filepath.Join(src, origin)
		if real, e := filepath.EvalSymlinks(dir); e != nil || real != dir {
			return "", fmt.Errorf("unexpected port directory %q", dir)
		}
		cmd := exec.CommandContext(ctx, "/usr/bin/make", "-C", dir, "-V", "${"+key+"}")
		cmd.Env = slices.Clone(env)
		if flavor != "" {
			cmd.Env = append(cmd.Env, "FLAVOR="+flavor)
		}
		cmd.Stderr = os.Stderr
		b, e := cmd.Output()
		if e != nil {
			return "", fmt.Errorf("getting %s for %s: %w", key, origin, e)
		}
		return strings.TrimSpace(string(b)), nil
	}
	l := &Layout{Ports: src, Moved: map[string]string{}}
	if err = l.readMoved(src); err != nil {
		return nil, err
	}
	pool := Pool{layout: l}
	if len(origins) == 0 {
		cats, e := query("", "", "SUBDIR")
		if e != nil {
			return nil, e
		}
		for _, cat := range strings.Fields(cats) {
			if !treeName.MatchString(cat) {
				return nil, fmt.Errorf("invalid category %q", cat)
			}
			ports, e := query(cat, "", "SUBDIR")
			if e != nil {
				return nil, e
			}
			for _, port := range strings.Fields(ports) {
				origins = append(origins, cat+"/"+port+"@all")
			}
		}
	}
	result := make([][]string, len(origins))
	gather := func(i int) error {
		spec, _, _ := strings.Cut(origins[i], "~")
		moved, e := pool.moved(spec)
		if e != nil {
			return e
		}
		path, flavor, _ := strings.Cut(moved, "@")
		flavors := []string{flavor}
		if flavor == "all" {
			list, e := query(path, "", "FLAVORS")
			if e != nil {
				return e
			}
			flavors = strings.Fields(list)
			if len(flavors) == 0 {
				flavors = []string{""}
			}
		} else if flavor == "-" {
			flavors[0] = ""
		}
		for _, f := range flavors {
			if f != "" && !ValidOrigin(path+"@"+f) {
				return fmt.Errorf("invalid flavor %q", f)
			}
			file, e := query(path, f, "DISTINFO_FILE")
			if e != nil {
				return e
			}
			if file == "" {
				continue
			}
			if !filepath.IsAbs(file) {
				file = filepath.Join(src, path, file)
			}
			real, e := filepath.EvalSymlinks(file)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil || !strings.HasPrefix(real, src+"/") {
				return fmt.Errorf("unexpected DISTINFO_FILE %q", file)
			}
			result[i] = append(result[i], real)
		}
		return nil
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(max(1, jobs), len(origins)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(origins) {
					return
				}
				if err := gather(i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	var files []string
	for _, v := range result {
		files = append(files, v...)
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

func ReadDistinfo(path string, keep map[string]bool) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("invalid distinfo file %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), " (")
		if !ok || key == "TIMESTAMP" {
			continue
		}
		if file, _, found := strings.Cut(rest, ") = "); found && filepath.IsLocal(file) {
			keep[filepath.Clean(file)] = true
		}
	}
	return sc.Err()
}
