package freebsd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Keep the owner file and the rollback archive outside the jail, while
// publishing the traditional .m/<master>/{ref,01,...} names for hooks.
// A mount link is never followed to decide what to unmount or destroy.
func makeMountLink(path, root string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if real, err := realDir(dir); err != nil || real != dir {
		return fmt.Errorf("unexpected master directory %s", dir)
	}
	return os.Symlink(root, path)
}

func validMasterName(name string) bool {
	return treeName.MatchString(strings.ReplaceAll(name, "@", "_"))
}

func removeMountLink(data, path, root string) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if filepath.Dir(dir) != filepath.Join(data, ".m") || !validMasterName(filepath.Base(dir)) ||
		(filepath.Base(path) != "ref" && !masterWorker.MatchString("job-"+filepath.Base(path))) {
		return errors.New("invalid mount link")
	}
	if real, err := realDir(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil || real != dir {
		return fmt.Errorf("unexpected master directory %s", dir)
	}
	target, err := os.Readlink(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || target != root {
		return fmt.Errorf("mount link changed at %s", path)
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	// The reference outlives all its workers. Never remove a non-empty
	// master directory or one containing a manual jail.
	if strings.HasSuffix(path, "/ref") {
		_ = os.Remove(dir)
	}
	return nil
}
