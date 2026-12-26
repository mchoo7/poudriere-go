package freebsd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"poudriere/internal/engine"
)

// These assignments must precede the operator's make.conf fragments. A port
// may start nested make processes which do not see the original arguments.
func (l *Layout) portMakeConf() []byte {
	var conf bytes.Buffer
	conf.WriteString("USE_PACKAGE_DEPENDS=yes\nBATCH=yes\nWRKDIRPREFIX=/wrkdirs\nPORTSDIR=/usr/ports\nPACKAGES=/packages\nDISTDIR=/distfiles\n")
	for _, overlay := range l.Overlays {
		fmt.Fprintln(&conf, "OVERLAYS+="+overlay.target)
	}
	if !l.Settings.NoForcePackage {
		conf.WriteString("FORCE_PACKAGE=yes\n")
	}
	if !l.Settings.NoPackageBuilding {
		conf.WriteString("PACKAGE_BUILDING=yes\nPACKAGE_BUILDING_FLAVORS=yes\n")
	}
	conf.Write(l.MakeConf)
	return conf.Bytes()
}

func (p *Pool) shouldSave(t engine.Task, err error) bool {
	if err == nil {
		if p.layout == nil {
			return false
		}
		origin, _, _ := strings.Cut(t.Origin, "@")
		tree, ok := p.layout.locate(origin)
		if !ok {
			return false
		}
		st, e := os.Stat(filepath.Join(tree.source, origin, ".keep"))
		return e == nil && st.Mode().IsRegular()
	}
	var failure *engine.PhaseFailure
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Phase {
	case "check-sanity", "pkg-depends", "fetch-depends", "fetch", "checksum", "extract-depends", "extract":
		return false
	}
	return true
}

// Query the port for the actual flavored WRKDIR and archive only that
// directory. Run tar in the same jail so no port path is resolved by the host.
func (p *Pool) archive(ctx context.Context, name string, t engine.Task, out io.Writer) error {
	var buf bytes.Buffer
	if err := p.make(ctx, name, t.Origin, &buf, out, "-V", "${WRKDIR}"); err != nil {
		return err
	}
	dir := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(dir, "/wrkdirs/") || filepath.Clean(dir) != dir || strings.ContainsAny(dir, "\x00\r\n") {
		return fmt.Errorf("invalid WRKDIR %q", dir)
	}
	flags := map[string]string{"tar": "", "tgz": "-z", "tbz": "-j", "txz": "-J", "tzst": "--zstd"}
	flag, ok := flags[p.WorkFormat]
	if !ok {
		return fmt.Errorf("invalid format for WRKDIR_ARCHIVE_FORMAT: %s", p.WorkFormat)
	}
	if err := os.MkdirAll(p.SaveWork, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(p.SaveWork, ".wrkdir-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	// With -f -, bsdtar pads the compressed stream to its block
	// size. That padding is an invalid second frame for zstd.
	args := []string{name, "/usr/bin/tar", "-cf", "/dev/stdout"}
	if flag != "" {
		args = append(args, flag)
	}
	args = append(args, "-C", filepath.Dir(dir), "--", filepath.Base(dir))
	err = p.cmd(ctx, file, out, jexec, args...)
	if err = errors.Join(err, file.Chmod(0644), file.Close()); err != nil {
		return err
	}
	_, pkg := t.Display()
	path := filepath.Join(p.SaveWork, pkg+"."+p.WorkFormat)
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved %s | %s wrkdir to: %s\n", t.Origin, pkg, path)
	return nil
}
