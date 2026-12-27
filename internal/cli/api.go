package cli

import (
	_ "embed"
	"poudriere/internal/config"
)

//go:embed shell/load.sh
var apiLoad string

//go:embed shell/defaults.sh
var apiDefaults string

//go:embed shell/context.sh
var apiContext string

//go:embed shell/api.sh
var apiRun string

//go:embed shell/helpers.sh
var registryHelpers string

// Keep configuration, helper functions and the caller's program in the
// same shell. Only fixed scripts are concatenated here.
var apiShell = config.ShellInit + apiLoad + config.ShellDefaults + config.BuildDefaults + apiDefaults +
	config.ShellColors + apiContext + registryHelpers + apiRun
