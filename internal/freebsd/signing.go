package freebsd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"poudriere/internal/config"
)

func signingKey(spec string) (string, string) {
	kind, path, typed := strings.Cut(spec, ":")
	if !typed {
		return "rsa", spec
	}
	return kind, path
}

// pkg repo signs the catalogue. The base system's bootstrap tool also
// needs a detached signature beside Latest/pkg.pkg. Only sign the staged
// archive and publish its signature once the signer has succeeded.
func signBootstrap(ctx context.Context, c config.Settings, dir string) error {
	if c.SigningCommand == "" && c.SigningKey == "" {
		return nil
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer r.Close()
	const pkg = "Latest/pkg.pkg"
	file, err := r.OpenFile(pkg, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if st, err := file.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("invalid bootstrap archive %s", pkg)
	}
	var input io.Reader = file
	var argv []string
	signature := pkg + ".pubkeysig"
	kind, path := signingKey(c.SigningKey)
	if c.SigningCommand != "" || kind == "rsa" {
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil {
			return err
		}
		sum := fmt.Sprintf("%x", hash.Sum(nil))
		if c.SigningCommand != "" {
			argv = strings.Fields(c.SigningCommand)
			if len(argv) == 0 {
				return fmt.Errorf("empty SIGNING_COMMAND")
			}
			signature = pkg + ".sig"
			sum += "\n"
		} else {
			argv = []string{"/usr/bin/openssl", "dgst", "-sha256", "-sign", path, "-binary"}
		}
		input = strings.NewReader(sum)
	} else {
		argv = []string{"/usr/local/sbin/pkg-static", "key", "--sign", "-t", kind, path}
	}
	tmp := signature + ".new"
	out, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer r.Remove(tmp)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, out, os.Stderr
	err = cmd.Run()
	closeErr := out.Close()
	if err != nil {
		return fmt.Errorf("signing pkg bootstrap: %w", err)
	}
	if closeErr != nil {
		return closeErr
	}
	if st, err := r.Lstat(tmp); err != nil || st.Size() == 0 {
		return fmt.Errorf("signer returned an empty bootstrap signature")
	}
	return r.Rename(tmp, signature)
}
