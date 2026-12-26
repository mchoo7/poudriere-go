package cli

import (
	"errors"
	"os"
	"slices"
	"testing"

	"poudriere/internal/config"
)

func TestImageScripts(t *testing.T) {
	for _, tc := range []string{"success", "pre", "prepare", "post"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			pre, post := dir+"/one script", dir+"/post"
			if e := os.WriteFile(pre, []byte("test \"$FAIL\" != pre\nvalue='a b'\nmarker() { echo \"$value\"; }\n"), 0644); e != nil {
				t.Fatal(e)
			}
			if e := os.WriteFile(post, []byte("test \"$FAIL\" != post\nmarker > \"$D/result\"\n"), 0644); e != nil {
				t.Fatal(e)
			}
			prepared := false
			err := imageScripts(t.Context(), config.Options{}, pre, post, []string{"D=" + dir, "FAIL=" + tc}, func(_ *imagePreparation) error {
				prepared = true
				if tc == "prepare" {
					return errors.New("failed")
				}
				return nil
			})
			data, _ := os.ReadFile(dir + "/result")
			if (err == nil) != (tc == "success") || prepared != (tc != "pre") || (string(data) == "a b\n") != (tc == "success") {
				t.Fatal(tc, err, prepared, string(data))
			}
		})
	}
}

func TestImagePreparesCustomDisk(t *testing.T) {
	d := t.TempDir()
	fixture(t, d, "pre", `SKIP_PREPARE=1
md=md4
HOSTNAME=fixture.local
echo "script output"`)
	called := false
	err := imageScripts(t.Context(), config.Options{}, d+"/pre", "", nil, func(pre *imagePreparation) error {
		called = true
		if pre.vars["SKIP_PREPARE"] == "" || pre.vars["md"] != "md4" || pre.vars["HOSTNAME"] != "fixture.local" {
			t.Fatalf("unexpected script result: %+v", pre)
		}
		return nil
	})
	if err != nil || !called {
		t.Fatal(called, err)
	}
}

func TestImageRegistryAndArchitecture(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "jails/arm/arch", "arm64.aarch64\n")
	fixture(t, dir, "pre", `
jail_exists arm
_jget arch arm arch
test "$(get_pkg_abi)" = aarch64
originspec_encode target misc/port flavor docs
`)
	fixture(t, dir, "post", `
test "$(get_uefi_bootname)" = bootaa64
test "$target" = misc/port@flavor~docs
`)
	if err := imageScripts(t.Context(), config.Options{}, dir+"/pre", dir+"/post", []string{"POUDRIERED=" + dir}, func(*imagePreparation) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestImageInstallerAndOverlay(t *testing.T) {
	d := t.TempDir()
	fixture(t, d, "pre", `
custom_world() {
    install_world
    EXTRADIR="path with spaces
and a newline"
}
INSTALLWORLD=custom_world
IMAGESIZE=123m
make_esp_file "efi file" 12 loader
`)
	fixture(t, d, "post", `ZFS_SEND_FLAGS=-R`)
	var calls []string
	err := imageScripts(t.Context(), config.Options{Command: "image"}, d+"/pre", d+"/post", nil, func(step *imagePreparation) error {
		calls = append(calls, step.stage)
		values := step.vars
		if values["IMAGESIZE"] != "123m" {
			t.Errorf("lost size in %s", step.stage)
		}
		switch step.stage {
		case "esp":
			if values["_esp_path"] != "efi file" || values["_esp_size"] != "12" || values["_esp_loader"] != "loader" {
				t.Error(values)
			}
		case "configure":
			if values["EXTRADIR"] != "path with spaces\nand a newline" {
				t.Error(values)
			}
		case "generate":
			if values["ZFS_SEND_FLAGS"] != "-R" {
				t.Error(values)
			}
		}
		return nil
	})
	if err != nil || !slices.Equal(calls, []string{"esp", "install_world", "configure", "generate"}) {
		t.Fatal(err, calls)
	}
}

func TestMediaSizes(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		swap      bool
	}{
		{"240m", "234m", false}, {"2G", "1953m", false}, {"1t", "976562m", false}, {"4m", "3814k", true}, {"1G", "931m", true}, {"", "0", true},
	} {
		if got, err := mediaSize(tc.raw, tc.swap); err != nil || got != tc.want {
			t.Error(tc, got, err)
		}
	}
	for _, v := range []string{"2k", "2", "-4m", "xg", "NaNm", "1e40m"} {
		if _, err := mediaSize(v, false); err == nil {
			t.Error(v)
		}
	}
}
