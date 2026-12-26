package freebsd

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"poudriere/internal/config"
)

func TestBootstrapSignature(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Latest"), 0755); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "Latest", "pkg.pkg")
	body := []byte("test archive")
	if err := os.WriteFile(pkg, body, 0644); err != nil {
		t.Fatal(err)
	}
	for i, command := range []string{"cat", "false", "true"} {
		err := signBootstrap(t.Context(), config.Settings{SigningCommand: command}, dir)
		if (err == nil) != (i == 0) {
			t.Fatalf("signer %s: %v", command, err)
		}
		if got, err := os.ReadFile(pkg + ".sig"); err != nil || string(got) != fmt.Sprintf("%x\n", sha256.Sum256(body)) {
			t.Fatalf("signature after %s: %q, %v", command, got, err)
		}
		if _, err := os.Lstat(pkg + ".sig.new"); !os.IsNotExist(err) {
			t.Fatalf("stale temporary signature after %s: %v", command, err)
		}
	}
}
