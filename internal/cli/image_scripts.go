package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"poudriere/internal/config"
)

// Only pass the values used by Go, even when the shell has inherited
// unrelated configuration or secrets. NUL framing preserves whitespace.
type imagePreparation struct {
	stage string
	vars  map[string]string
	reply string
}

var imageFields = strings.Fields(`SKIP_PREPARE md HOSTNAME IMAGESIZE SWAPSIZE SWAPBEFORE
MINIROOT EXTRADIR PACKAGELIST PKGBASELIST ZFS_COMPATIBILITY ZFS_SEND_FLAGS
ZFS_POOL_NAME ZFS_BEROOT_NAME ZFS_BOOTFS_NAME SNAPSHOT_NAME ORIGIN_IMAGE
_esp_path _esp_size _esp_loader`)

// The original image command sources both scripts in one shell. Keep that
// shell alive while Go stages the tree. Use dedicated descriptors so script
// output and stdin cannot be mistaken for the synchronization messages.
func imageScripts(ctx context.Context, o config.Options, before, after string, env []string, handle func(*imagePreparation) error) error {
	if before == "" && after == "" {
		opts := &imagePreparation{vars: make(map[string]string)}
		for _, item := range env {
			k, v, _ := strings.Cut(item, "=")
			opts.vars[k] = v
		}
		for _, step := range []string{opts.vars["INSTALLWORLD"], "configure", "generate"} {
			opts.stage = step
			if err := handle(opts); err != nil {
				return err
			}
		}
		return nil
	}
	for _, path := range []*string{&before, &after} {
		if *path == "" {
			continue
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return err
		}
		*path = absolute
	}
	ready, signal, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ready.Close()
	defer signal.Close()
	resume, proceed, err := os.Pipe()
	if err != nil {
		return err
	}
	defer resume.Close()
	defer proceed.Close()
	var fields []string
	for _, field := range imageFields {
		fields = append(fields, `"${`+field+`-}"`)
	}
	script := registryHelpers + `
get_pkg_abi() {
    case "$arch" in
        amd64|i386) echo "$arch" ;;
        arm64.aarch64) echo aarch64 ;;
        arm.armv7) echo armv7 ;;
    esac
}
get_uefi_bootname() {
    case "$arch" in
        amd64) echo bootx64 ;;
        arm64.aarch64) echo bootaa64 ;;
        i386) echo bootia32 ;;
        arm.armv7) echo bootarm ;;
        *) echo boot ;;
    esac
}
_image_step() {
    printf '%s\000' "$1" ` + strings.Join(fields, " ") + ` >&3
    IFS= read -r _image_reply <&4 || exit 1
}
install_world() { _image_step install_world; }
install_world_from_pkgbase() { _image_step install_world_from_pkgbase; }
rawdisk_prepare() {
    _image_step rawdisk
    md=$_image_reply
}
make_esp_file() {
    _esp_path=$1 _esp_size=$2 _esp_loader=$3 _image_step esp
}
delete_image() { _image_step cleanup; md=; }
cleanup_image() { echo "Error while create image. cleaning up." >&2; delete_image; }
PRE_BUILD_SCRIPT=$1
POST_BUILD_SCRIPT=$2
: "${INSTALLWORLD:=install_world}"
CLEANUP_HOOK=cleanup_image
SKIP_PREPARE=
md=
shift 2
if [ -n "$PRE_BUILD_SCRIPT" ]; then . "$PRE_BUILD_SCRIPT"; fi
if [ -z "$SKIP_PREPARE" ] && [ "$MAINMEDIATYPE" = rawdisk ]; then rawdisk_prepare; fi
"$INSTALLWORLD"
_image_step configure
if [ -n "$POST_BUILD_SCRIPT" ]; then . "$POST_BUILD_SCRIPT"; fi
_image_step generate
exec 3>&- 4<&-`
	cmd := exec.CommandContext(ctx, "/bin/sh", append(o.ShellArgs(script), before, after)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{signal, resume}
	if err = cmd.Start(); err != nil {
		return err
	}
	signal.Close()
	resume.Close()
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		ready.Close()
	}()
	reader := bufio.NewReader(io.LimitReader(ready, 1<<20))
	read := func() (string, error) {
		text, e := reader.ReadString(0)
		return strings.TrimSuffix(text, "\x00"), e
	}
	for {
		stage, e := read()
		if e != nil {
			proceed.Close()
			return errors.Join(errors.New("image script stopped before generation"), <-done)
		}
		step := &imagePreparation{stage: stage, vars: make(map[string]string, len(imageFields))}
		for _, field := range imageFields {
			if step.vars[field], e = read(); e != nil {
				proceed.Close()
				return errors.Join(e, <-done)
			}
		}
		if err = handle(step); err != nil {
			proceed.Close()
			<-done
			return err
		}
		if _, err = fmt.Fprintln(proceed, step.reply); err != nil {
			return errors.Join(err, <-done)
		}
		if stage == "generate" {
			return <-done
		}
	}
}

// A tmpfs work directory is on a different filesystem. Finish the copy
// beside the destination before replacing a previously published image.
func publishImage(ctx context.Context, src, dst string, inMemory bool) error {
	if !inMemory {
		return os.Rename(src, dst)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = runTool(ctx, "/bin/cp", "-p", src, tmp.Name()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
