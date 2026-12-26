package freebsd

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type tree struct{ source, target string }

var treeName = regexp.MustCompile(`^[[:alnum:]_][-[:alnum:]_.+]*$`)

// Mount overlays in the same order as repeated -O flags. The first tree
// containing a port wins. Reads of MOVED never execute host makefiles.
func (p *Pool) Trees(registry string, names []string) error {
	if p.layout == nil {
		if len(names) != 0 {
			return fmt.Errorf("-O requires automatic builders")
		}
		return nil
	}
	l := p.layout
	seen := map[string]bool{}
	for _, name := range names {
		if !treeName.MatchString(name) || seen[name] {
			return fmt.Errorf("invalid or repeated overlay %q", name)
		}
		seen[name] = true
		if err := p.pin(filepath.Join(registry, "ports", name)); err != nil {
			return err
		}
		source, err := PortsDir(registry, name)
		if err != nil {
			return err
		}
		l.Overlays = append(l.Overlays, tree{source, "/overlays/" + name})
	}
	l.Moved = map[string]string{}
	for _, t := range l.trees() {
		if err := l.readMoved(t.source); err != nil {
			return err
		}
	}
	return nil
}

func (l *Layout) trees() []tree {
	list := make([]tree, 0, len(l.Overlays)+1)
	list = append(list, l.Overlays...)
	return append(list, tree{l.Ports, "/usr/ports"})
}

func (l *Layout) readMoved(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open("MOVED")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		row := strings.SplitN(scan.Text(), "|", 4)
		if len(row) == 4 && ValidOrigin(row[0]) && (row[1] == "" || ValidOrigin(row[1])) {
			if _, ok := l.Moved[row[0]]; !ok {
				l.Moved[row[0]] = row[1]
			}
		}
	}
	return scan.Err()
}

func (l *Layout) locate(path string) (tree, bool) {
	for _, t := range l.trees() {
		if fi, err := os.Stat(filepath.Join(t.source, path, "Makefile")); err == nil && fi.Mode().IsRegular() {
			return t, true
		}
	}
	return tree{}, false
}

// An origin may have been reintroduced after a move. Stop at a port
// that exists today and carry the requested flavor across tree moves.
func (p *Pool) moved(spec string) (string, error) {
	if !ValidOrigin(spec) {
		return "", fmt.Errorf("unsupported origin %q", spec)
	}
	if base, sub, ok := strings.Cut(spec, "~"); ok {
		moved, err := p.moved(base)
		if err != nil {
			return "", err
		}
		return moved + "~" + sub, nil
	}
	if p.layout == nil {
		return spec, nil
	}
	seen := map[string]bool{}
	for {
		if seen[spec] {
			return "", fmt.Errorf("cycle in MOVED at %s", spec)
		}
		seen[spec] = true
		origin, flavor, has := strings.Cut(spec, "@")
		if _, ok := p.layout.locate(origin); ok {
			return spec, nil
		}
		next, found := p.layout.Moved[spec]
		if !found && has {
			next, found = p.layout.Moved[origin]
			if next != "" && !strings.Contains(next, "@") {
				next += "@" + flavor
			}
		}
		if !found {
			return "", fmt.Errorf("no such port: %s", spec)
		}
		if next == "" {
			return "", fmt.Errorf("port expired: %s", spec)
		}
		spec = next
	}
}
