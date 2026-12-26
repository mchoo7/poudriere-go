package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"poudriere/internal/build"
	"poudriere/internal/storage"
)

// LegacyBuild is a snapshot of the shell engine's terminal results. Package
// keys are the producers used by the scheduler, not filenames from the logs.
type LegacyBuild struct {
	Started int64
	Results map[string]Outcome
	order   []string
}

// Legacy reads the previous results before repository selection. Execute
// validates them again under the build lock before changing any projections.
func (c Run) Legacy(g *Graph) (*LegacyBuild, error) {
	master := c.Jail + "-" + c.Tree
	if c.Set != "" {
		master += "-" + c.Set
	}
	if !build.Valid(master) || !build.Valid(c.Name) || c.Name == "latest" || c.Name == "latest-done" {
		return nil, errors.New("invalid build identity")
	}
	parent, err := os.OpenRoot(filepath.Join(c.Root, master))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	st, err := parent.Lstat(c.Name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("unsafe build directory %q", c.Name)
	}
	r, err := parent.OpenRoot(c.Name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if _, err = r.Lstat(storage.Marker); err == nil {
		return nil, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if _, err = r.Lstat(pendingMarker); err == nil {
		if _, err = r.Lstat(".poudriere.mastername"); os.IsNotExist(err) {
			return nil, nil
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if _, err = r.Lstat(".plan.json"); err == nil {
		return nil, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return readLegacy(r, c, master, g)
}

func legacyFile(r *os.Root, key string) (*os.File, error) {
	f, err := r.OpenFile(".poudriere."+key, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("invalid legacy build file %s", key)
	}
	return f, nil
}

func legacyField(r *os.Root, key string) (string, error) {
	f, err := legacyFile(r, key)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if len(b) > 4096 {
		return "", fmt.Errorf("oversized build field %s", key)
	}
	return strings.TrimRight(string(b), "\n"), err
}

func readLegacy(r *os.Root, c Run, master string, g *Graph) (*LegacyBuild, error) {
	for key, want := range map[string]string{"mastername": master, "buildname": c.Name, "jailname": c.Jail, "ptname": c.Tree, "setname": c.Set} {
		s, err := legacyField(r, key)
		if errors.Is(err, fs.ErrNotExist) && key == "setname" && want == "" {
			continue
		}
		if err != nil || s != want {
			return nil, fmt.Errorf("cannot resume unmanaged or mismatched build (%s)", key)
		}
	}
	started, err := legacyField(r, "started")
	if err != nil {
		return nil, err
	}
	epoch, err := strconv.ParseInt(started, 10, 64)
	if err != nil || epoch <= 0 {
		return nil, errors.New("invalid original build start time")
	}
	if c.Dry {
		return nil, errors.New("use a different -B for a dry run of an existing build")
	}
	// A partial import may have created the private result directory but
	// won't have written to it until the manifest is committed.
	if st, err := r.Lstat(".results"); err == nil {
		if !st.IsDir() {
			return nil, errors.New("unsafe result directory")
		}
		entries, err := fs.ReadDir(r.FS(), ".results")
		if err != nil || len(entries) != 0 {
			return nil, errors.New("existing native results without a plan")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	owners := make(map[string]string, len(g.tasks))
	for key, t := range g.tasks {
		_, pkg := t.Display()
		owners[pkg] = key
	}
	out := &LegacyBuild{Started: epoch, Results: make(map[string]Outcome)}
	for _, kind := range []string{"built", "failed", "skipped", "ignored", "fetched", "inspected"} {
		f, err := legacyFile(r, "ports."+kind)
		if os.IsNotExist(err) && kind != "built" {
			continue
		}
		if err != nil {
			return nil, err
		}
		err = out.readOutcomes(f, kind, g, owners)
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (b *LegacyBuild) readOutcomes(f io.Reader, kind string, g *Graph, owners map[string]string) error {
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			continue
		}
		origin, rest, _ := strings.Cut(line, " ")
		pkg, detail, _ := strings.Cut(rest, " ")
		key, found := owners[pkg]
		t := g.tasks[key]
		display, _ := t.Display()
		if !found || (origin != display && origin != t.Requester()) {
			return fmt.Errorf("original %s result %q does not match this plan", kind, line)
		}
		o := Outcome{Package: key, Result: kind, Detail: detail}
		switch kind {
		case "built", "failed":
			elapsed := detail
			o.Detail = ""
			if kind == "failed" {
				i := strings.LastIndexByte(detail, ' ')
				if i <= 0 {
					return fmt.Errorf("invalid original failure for %s", pkg)
				}
				o.Detail, elapsed = detail[:i], detail[i+1:]
			}
			var err error
			o.Elapsed, err = strconv.Atoi(elapsed)
			if err != nil || o.Elapsed < 0 {
				return fmt.Errorf("invalid original duration for %s", pkg)
			}
		case "skipped":
			blocker, ok := owners[detail]
			if !ok || blocker == key {
				return fmt.Errorf("invalid original skip reason for %s", pkg)
			}
			o.Detail = blocker
		}
		if old, ok := b.Results[key]; !ok {
			b.order = append(b.order, key)
		} else if old != o {
			return fmt.Errorf("conflicting original results for %s", pkg)
		}
		b.Results[key] = o
	}
	return scan.Err()
}
