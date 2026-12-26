package freebsd

import (
	"os"
	"testing"
)

func TestMountLinkOwnership(t *testing.T) {
	data := t.TempDir()
	root := t.TempDir()
	path := data + "/.m/test-default/01"
	if err := makeMountLink(path, root); err != nil {
		t.Fatal(err)
	}
	if err := makeMountLink(path, data); err == nil {
		t.Fatal("replaced a live mount link")
	}
	if err := removeMountLink(data, path, data); err == nil {
		t.Fatal("unlinked another builder")
	}
	if err := removeMountLink(data, path, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, data+"/.m/other"); err != nil {
		t.Fatal(err)
	}
	if err := makeMountLink(data+"/.m/other/01", root); err == nil {
		t.Fatal("followed master symlink")
	}
}
