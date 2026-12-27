package config

import (
	_ "embed"
	"runtime"
)

// ShellArgs applies the dispatcher's errexit exceptions to configuration
// sourcing and the api command. Trace output goes to stderr, separate from
// the NUL-delimited settings stream.
func (o Options) ShellArgs(program string) []string {
	name := "poudriere"
	if o.Command != "" && o.Command != "web" {
		name = "/usr/local/share/poudriere/" + o.Command + ".sh"
	}
	var flags []string
	if o.Trace {
		flags = append(flags, "-x")
	}
	switch o.Command {
	case "jail", "ports", "daemon", "status", "options":
		if !o.Errexit {
			return append(flags, "-c", program, name)
		}
	}
	flags = append(flags, "-e")
	if runtime.GOOS == "freebsd" {
		flags = append(flags, "-o", "pipefail")
	}
	return append(flags, "-c", program, name)
}

// ShellInit makes the platform and script context visible to conditional
// configuration before any poudriere.conf is sourced.

//go:embed environment.sh
var ShellInit string

// Evaluate derived values after sourcing all configuration layers.
//
//go:embed defaults.sh
var ShellDefaults string

//go:embed colors.sh
var ShellColors string

//go:embed load.sh
var sourceFiles string

//go:embed hooks.sh
var captureExports string

//go:embed build_defaults.sh
var BuildDefaults string

//go:embed export.sh
var exportSettings string

// Configuration captures stdout. The api command uses descriptor 1.
var readSettings = ShellInit + sourceFiles + ShellDefaults + "_pd_stdout=3\n" + ShellColors + captureExports + BuildDefaults + exportSettings
