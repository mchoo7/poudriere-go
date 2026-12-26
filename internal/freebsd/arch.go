package freebsd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func Arch(arch string) (target, cpu string) {
	target, cpu, ok := strings.Cut(arch, ".")
	if !ok {
		cpu = target
		switch target {
		case "aarch64":
			target = "arm64"
		case "armv6", "armv7":
			target = "arm"
		case "riscv64":
			target = "riscv"
		case "powerpc64", "powerpc64le":
			target = "powerpc"
		}
	}
	return target, cpu
}

func Emulated(arch string) bool {
	if arch == "" {
		return false
	}
	_, cpu := Arch(arch)
	switch runtime.GOARCH {
	case "amd64":
		return cpu != "amd64" && cpu != "i386"
	case "386":
		return cpu != "i386"
	case "arm64":
		return cpu != "aarch64" && cpu != "arm64" && cpu != "armv7"
	case "arm":
		return cpu != "armv6" && cpu != "armv7"
	}
	return runtime.GOARCH != cpu
}

func emulator(tool, arch string) (string, error) {
	_, cpu := Arch(arch)
	out, err := exec.Command(tool, "lookup", cpu).Output()
	if err != nil {
		return "", fmt.Errorf("register an interpreter for %s with binmiscctl: %w", cpu, err)
	}
	for line := range strings.Lines(string(out)) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || key != "interpreter" {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 || !filepath.IsAbs(fields[0]) || filepath.Clean(fields[0]) != fields[0] {
			break
		}
		return fields[0], nil
	}
	return "", errors.New("missing emulator path")
}

// FreeBSD's ldconfig rc script also executes ld-elf32.so.1 when lib32
// is installed. An arm64 emulator cannot run that ARM executable.
func compatInterpreter(tool, arch, base string) string {
	if _, cpu := Arch(arch); cpu != "aarch64" {
		return ""
	}
	if s, err := os.Lstat(filepath.Join(base, "libexec/ld-elf32.so.1")); err != nil || !s.Mode().IsRegular() {
		return ""
	}
	for _, cpu := range []string{"armv7", "armv6", "arm"} {
		if path, err := emulator(tool, cpu); err == nil {
			return path
		}
	}
	return ""
}

// The host binary activator names an absolute interpreter path. Populate
// it in each disposable jail without changing the registered template.
func installInterpreter(root, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	rel := strings.TrimPrefix(path, "/")
	if err = r.MkdirAll(filepath.Dir(rel), 0755); err != nil {
		return err
	}
	if err = r.Remove(rel); err != nil && !os.IsNotExist(err) {
		return err
	}
	return r.WriteFile(rel, data, 0555)
}
