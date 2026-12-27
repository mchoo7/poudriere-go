package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"poudriere/internal/config"
)

var nameRE = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_+.-]*$")

// Set names may contain a flavor selector. Do not relax the rules
// for jail, ports tree, or dataset names.
func validSet(name string) bool { return validName(strings.ReplaceAll(name, "@", "_")) }

func validName(name string) bool { return nameRE.MatchString(name) }
func field(dir, key string) string {
	b, _ := os.ReadFile(filepath.Join(dir, key))
	return strings.TrimSpace(string(b))
}
func runTool(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return nil
}

// Match confirm_if_tty for jail and ports deletion only. A character
// device such as /dev/null is not necessarily a terminal.
func confirmDelete(prompt string) bool {
	var size [4]uint16
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return errno != 0 || confirm(prompt)
}

func confirm(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt, " [y/N] ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	}
	return false
}
func lockDir(path string) (*os.File, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("%s in use: %w", path, err)
	}
	return dir, nil
}

type treeCommand struct {
	options                   config.Options
	settings                  config.Settings
	flags                     flags
	action                    byte
	op, kind, name, base, dir string
	remote                    bool
	args                      []string
}

func manage(ctx context.Context, o config.Options, kind string, args []string, unprivileged bool) (int, error) {
	jail := kind == "jail"
	spec := "B:cDFuU:dklp:qf:nM:m:vy"
	actions := "cdlu"
	if jail {
		spec = "bBiJ:j:v:a:z:m:nf:M:sdkK:lqcip:r:uU:t:z:P:S:DxXC:y"
		actions = "cdilskur"
	}
	f, rest, err := parseFlags(args, spec)
	if err != nil || len(rest) > 0 {
		return usageError(kind, err)
	}
	var action byte
	for i := range actions {
		if f.has(actions[i]) {
			if action != 0 {
				return usageError(kind, nil)
			}
			action = actions[i]
		}
	}
	if action == 0 {
		return usageError(kind, nil)
	}
	op := kind + " " + map[byte]string{
		'c': "create", 'd': "delete", 'l': "list", 'u': "update",
		'i': "info", 's': "start", 'k': "stop", 'r': "rename",
	}[action]
	name := cmp.Or(f.get('p'), "default")
	reg := "ports"
	if jail {
		reg = "jails"
		name = f.get('j')
		o.Jail = name
	}
	if action != 'l' && jail && name == "" {
		return usageError(op, errors.New("specify a jail with -j"))
	}
	if action == 'c' && strings.Contains(name, ".") || action == 'r' && strings.Contains(f.get('r'), ".") {
		return 1, fmt.Errorf("%s names cannot contain a period", kind)
	}
	if action != 'l' && !validName(name) {
		return usageError(op, errors.New("missing or invalid name"))
	}
	if jail {
		o.Tree = f.get('p')
		o.Set = f.get('z')
		if o.Tree != "" && !validName(o.Tree) || o.Set != "" && !validSet(o.Set) {
			return 64, errors.New("invalid jail selector")
		}
	} else {
		o.Tree = name
		o.ImplicitTree = !f.has('p')
	}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	base := filepath.Join(c.Registry, reg)
	if action == 'l' {
		return result(listCatalog(base, jail, f.has('n'), f.has('q')))
	}
	if jail && (action == 's' || action == 'k' || action == 'i') {
		o.Tree = cmp.Or(o.Tree, "default")
		masterMount(c, o.Master(), false)
	}
	if action == 's' && jail && absent(c.Registry, "ports", o.Tree) {
		return terminal(c.Colors).missingTree(op, o.Tree, false)
	}
	remote := action != 'i' && unprivileged
	if remote && action == 'd' && !f.has('y') {
		if !confirmDelete("Delete " + kind + " " + name + "?") {
			return 1, fmt.Errorf("deletion of %s %s cancelled", kind, name)
		}
		args = append([]string{"-y"}, args...)
	}
	if remote && jail && action != 'c' && action != 'u' {
		if action == 'd' && absent(c.Registry, reg, name) {
			terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
		}
		return forward(ctx, c, kind, args, false)
	}
	// An invalid import can only report an error. Check for a duplicate
	// name as usual, without creating a registry just to lock it.
	missingRoot := jail && action == 'c' && f.get('m') == "null" && f.get('M') == ""
	if !remote && action != 'i' && !missingRoot {
		if err = os.MkdirAll(base, 0755); err != nil {
			return 1, err
		}
		lock, err := lockDir(base)
		if err != nil {
			return 1, err
		}
		defer lock.Close()
	}

	a := treeCommand{options: o, settings: c, flags: f, action: action, op: op, kind: kind, name: name, base: base, dir: filepath.Join(base, name), remote: remote, args: args}
	if jail {
		return a.jailAction(ctx)
	}
	return a.portsAction(ctx)
}

// withTree checks existence before forwarding. Local writers keep the
// registration locked for the entire operation.
func (a treeCommand) withTree(ctx context.Context, run func(context.Context, string, string) (int, error)) (int, error) {
	c, name, dir, op, kind, action := a.settings, a.name, a.dir, a.op, a.kind, a.action
	jail := kind == "jail"
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		if os.IsNotExist(err) {
			if !jail {
				return terminal(c.Colors).missingTree(op, name, false)
			}
			switch action {
			case 's':
				return terminal(c.Colors).diagnostic(1, op, "missing architecture metadata for jail "+name, false)
			case 'd':
				return a.cleanOrphan(ctx)
			case 'i', 'u', 'r':
				return terminal(c.Colors).missingJail(op, name)
			}
		}
		return 1, fmt.Errorf("no such %s: %s", kind, name)
	}
	if a.remote {
		return forward(ctx, c, kind, a.args, false)
	}
	mnt := field(dir, "mnt")
	method := field(dir, "method")
	if !filepath.IsAbs(mnt) || filepath.Clean(mnt) != mnt || mnt == "/" {
		return 1, errors.New("unsafe registered mountpoint")
	}
	if action == 'i' || action == 's' || action == 'k' {
		return run(ctx, mnt, method)
	}
	busy := func() (int, error) {
		if jail && (action == 'u' || action == 'd') {
			return terminal(c.Colors).diagnostic(1, op, "jail is running: "+name, false)
		}
		return 1, fmt.Errorf("%s is in use", name)
	}
	regLock, err := lockDir(dir)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return busy()
	}
	if err != nil {
		return 1, err
	}
	defer regLock.Close()
	// Unregistering a null ports tree only removes this registry entry.
	// Local builds hold its shared lock. A jail in a different registry
	// can legitimately have a tree with the same name (often "default").
	unregisterTree := !jail && method == "null" && action == 'd'
	if runtime.GOOS == "freebsd" && !unregisterTree && !(jail && action == 'd') {
		data, err := exec.CommandContext(ctx, "/usr/sbin/jls", "-d", "name").Output()
		if err != nil {
			return 1, err
		}
		for _, active := range strings.Fields(string(data)) {
			if jail && strings.HasPrefix(active, name+"-") || !jail && strings.Contains("-"+active+"-", "-"+name+"-") {
				return busy()
			}
		}
	}
	return run(ctx, mnt, method)
}

func (a treeCommand) deleteTree(ctx context.Context, mnt, method string) (int, error) {
	f, kind, name, c, dir := a.flags, a.kind, a.name, a.settings, a.dir
	jail := kind == "jail"
	if !f.has('y') && !confirmDelete("Delete "+kind+" "+name+"?") {
		return 1, fmt.Errorf("deletion of %s %s cancelled", kind, name)
	}
	if jail {
		if e := cleanJail(ctx, c, name, f['C']); e != nil {
			return 1, e
		}
	}
	if method != "null" && method != "none" && !f.has('k') {
		dataset, owned := ownedTree(c, dir, mnt, method)
		if !owned {
			terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Cannot verify ownership, preserving "+mnt, false)
		} else if _, err := os.Lstat(mnt); !os.IsNotExist(err) || dataset != "" && dataset != "none" {
			if dataset == "none" {
				dataset = ""
			}
			tree := managedTree{path: mnt, dataset: dataset, shellJail: jail && field(dir, "managed") == ""}
			if err := tree.remove(ctx); err != nil {
				return 1, err
			}
		}
	}
	return result(os.RemoveAll(dir))
}

func (a treeCommand) touch() error {
	return os.WriteFile(filepath.Join(a.dir, "timestamp"), []byte(fmt.Sprintln(time.Now().Unix())), 0644)
}
