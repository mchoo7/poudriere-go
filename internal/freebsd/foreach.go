package freebsd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// PortScriptError distinguishes an invalid selection or a script failure
// from an error creating or releasing the reference jail.
type PortScriptError struct {
	Missing string
	Cause   error
}

func (e *PortScriptError) Error() string { return e.Cause.Error() }
func (e *PortScriptError) Unwrap() error { return e.Cause }

// The foreachport hook and every script invocation share the same jail.
// Install the script during provisioning, before the hook can inspect it.
func (p *Pool) WithPortScript(ctx context.Context, script []byte, hooks JailHooks, run func() error) error {
	l := p.layout
	network := l.Network
	l.Script, l.Network = script, true
	defer func() { l.Script, l.Network = nil, network }()
	return p.WithReference(ctx, hooks, run)
}

// Read SUBDIR entries in tree order, as listed_ports does. In particular,
// -a visits each origin once, without expanding the port's FLAVORS.
func subdirs(root *os.Root, path string) ([]string, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var dirs []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		key, dir, ok := strings.Cut(line, "+=")
		if ok && strings.TrimSpace(key) == "SUBDIR" {
			dirs = append(dirs, strings.Fields(dir)...)
		}
	}
	return dirs, sc.Err()
}

func (p *Pool) scriptOrigins(root *os.Root, s Selection, warn func(string)) ([]string, error) {
	var ports []string
	if !s.All {
		for _, spec := range s.Origins {
			moved, err := p.moved(spec)
			if err != nil {
				return nil, &PortScriptError{Missing: spec, Cause: err}
			}
			if moved != spec && s.OnMove != nil {
				s.OnMove(spec, moved)
			}
			ports = append(ports, moved)
		}
		return ports, nil
	}
	cats, err := subdirs(root, "Makefile")
	if err != nil {
		return nil, err
	}
	for _, cat := range cats {
		if !treeName.MatchString(cat) {
			return nil, fmt.Errorf("invalid port category %q", cat)
		}
		dirs, err := subdirs(root, cat+"/Makefile")
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			origin := cat + "/" + dir
			if !treeName.MatchString(dir) || !ValidOrigin(origin) {
				return nil, fmt.Errorf("invalid port origin %q", origin)
			}
			if st, err := root.Stat(origin); err != nil || !st.IsDir() {
				warn(fmt.Sprintf("Nonexistent origin listed in category Makefiles in %q: %s (skipping)", p.Selectors.Tree, origin))
				continue
			}
			ports = append(ports, origin)
		}
	}
	return ports, nil
}

// Buffer only one line of a job's stderr. Bound memory for scripts
// producing a large stream with no newlines.
type scriptStderr struct {
	pending bytes.Buffer
	emit    func(string)
}

func (w *scriptStderr) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) != 0 {
		chunk := data[:min(len(data), 64<<10-w.pending.Len())]
		line, _, newline := bytes.Cut(chunk, []byte{'\n'})
		w.pending.Write(line)
		data = data[len(line):]
		if newline {
			data = data[1:]
		}
		if newline || w.pending.Len() == 64<<10 {
			w.emit(w.pending.String())
			w.pending.Reset()
		}
	}
	return n, nil
}

func (p *Pool) runPortScript(ctx context.Context, spec string, args []string, warn func(string)) error {
	base, sub, _ := strings.Cut(spec, "~")
	origin, flavor, _ := strings.Cut(base, "@")
	cmd := []string{"-d", "/usr/ports/" + origin, p.reference, "/usr/bin/env", "PORTSDIR=/usr/ports"}
	if flavor != "" {
		cmd = append(cmd, "FLAVOR="+flavor)
	}
	if sub != "" {
		cmd = append(cmd, "SUBPKG="+sub)
	}
	cmd = append(cmd, "/tmp/script")
	c := p.layout.Settings.Colors
	stderr := scriptStderr{emit: func(line string) {
		warn("(" + c.Port + spec + c.Reset + ")" + c.Warn + ": " + line)
	}}
	err := p.cmd(ctx, os.Stdout, &stderr, jexec, append(cmd, args...)...)
	if stderr.pending.Len() > 0 {
		stderr.emit(stderr.pending.String())
	}
	return err
}

func (p *Pool) Foreach(ctx context.Context, s Selection, args []string, msg func(string, ...any), warn func(string)) error {
	root, err := os.OpenRoot(p.layout.Ports)
	if err != nil {
		return err
	}
	defer root.Close()
	features, err := p.query(ctx, p.reference, "ports-mgmt/pkg", "PORTS_FEATURES")
	if err != nil {
		return fmt.Errorf("looking up ports features: %w", err)
	}
	if data, _ := root.ReadFile("Mk/bsd.options.mk"); bytes.Contains(data, []byte("SELECTED_OPTIONS")) {
		features = append(features, "SELECTED_OPTIONS")
	}
	if len(features) != 0 {
		msg("Ports supports: %s", strings.Join(features, " "))
	}
	ports, err := p.scriptOrigins(root, s, warn)
	if err != nil {
		return err
	}
	work := make(chan string)
	var wg sync.WaitGroup
	var once sync.Once
	for range min(max(1, s.PrepareJobs), len(ports)) {
		wg.Go(func() {
			for spec := range work {
				if e := p.runPortScript(ctx, spec, args, warn); e != nil {
					once.Do(func() { err = &PortScriptError{Cause: fmt.Errorf("%s: %w", spec, e)} })
				}
			}
		})
	}
	for _, spec := range ports {
		if ctx.Err() != nil {
			break
		}
		work <- spec
	}
	close(work)
	wg.Wait()
	return errors.Join(err, ctx.Err())
}
