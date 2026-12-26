package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// PortSettings assembles make.conf in the same order as setup_makeconf.
// Saved options, unlike make.conf, come from the first matching directory.
func (o Options) PortSettings(registry string) (makeConf []byte, options string, err error) {
	paths := []string{filepath.Join(registry, "make.conf")}
	for _, prefix := range o.Prefixes() {
		paths = append(paths, filepath.Join(registry, prefix+"make.conf"))
	}
	plugins, e := os.ReadDir(filepath.Join(registry, "hooks/plugins"))
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, "", e
	}
	for _, plugin := range plugins {
		if plugin.IsDir() {
			paths = append(paths, filepath.Join(registry, "hooks/plugins", plugin.Name(), "make.conf"))
		}
	}
	var contents bytes.Buffer
	var seen []string
	for _, path := range paths {
		real, e := filepath.EvalSymlinks(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, "", e
		}
		if slices.Contains(seen, real) {
			continue
		}
		seen = append(seen, real)
		data, e := os.ReadFile(real)
		if e != nil {
			return nil, "", e
		}
		for line := range bytes.Lines(data) {
			if !bytes.HasPrefix(line, []byte("DEVELOPER=")) {
				contents.Write(line)
			}
		}
		contents.WriteByte('\n')
	}
	names := []string{o.Master()}
	if o.Set != "" {
		names = append(names, o.Jail+"-"+o.Set, o.Jail+"-"+o.Tree, o.Tree+"-"+o.Set, o.Set)
	}
	for _, name := range append(names, o.Tree, o.Jail, "") {
		if name != "" {
			name += "-"
		}
		path := filepath.Join(registry, name+"options")
		st, e := os.Stat(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, "", e
		}
		if st.IsDir() {
			options, err = filepath.EvalSymlinks(path)
			break
		}
	}
	return contents.Bytes(), options, err
}
