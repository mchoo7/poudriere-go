package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"poudriere/internal/build"
	"poudriere/internal/engine"
)

func (b buildOptions) msg(format string, args ...any) {
	if b.dry {
		format = "%s[Dry Run]%s " + format
		args = append([]any{b.ui.Dry, b.ui.Reset}, args...)
	}
	message(b.started, format, args...)
}

func (ui terminal) resultColor(result string) string {
	switch result {
	case "built":
		return ui.Success
	case "failed":
		return ui.Fail
	case "ignored", "inspected":
		return ui.Ignore
	case "skipped":
		return ui.Skip
	case "fetched":
		return ui.Fetched
	}
	return ""
}

func (b buildOptions) progress(id int, t engine.Task, outcome engine.Outcome) {
	result, elapsed := outcome.Result, outcome.Elapsed
	color := b.ui.resultColor(result)
	origin, pkg := t.Display()
	phase, detail := "Building", ""
	switch result {
	case "built":
		phase, detail = "Finished", ": Success"
	case "failed":
		phase, detail = "Finished", ": Failed"
		if stage, _, _ := strings.Cut(outcome.Detail, " "); stage != "" {
			detail += ": " + b.ui.Phase + stage
		}
	case "inspected":
		phase, detail = "Finished", ": Nothing to do"
	case "fetched":
		phase = "Fetched"
	case "ignored":
		phase, detail = "Ignoring", ": "+t.Ignore
	case "skipped":
		phase = "Skipping"
	}
	prefix := ""
	if id != 0 {
		prefix = fmt.Sprintf("[%02d] [%s] ", id, build.Duration(elapsed))
	}
	title := fmt.Sprintf("%-10s", phase)
	if color != "" {
		title = color + title + b.ui.Reset
		if detail != "" {
			detail = color + detail + b.ui.Reset
		}
	}
	b.msg("%s%s %s%s | %s%s%s", prefix, title, b.ui.Port, origin, pkg, b.ui.Reset, detail)
}

// Use the same projections that status and the dashboard read, including
// previously committed results when a build was resumed.
func (b buildOptions) summary(root string) error {
	store, err := build.Open(root)
	if err != nil {
		return err
	}
	defer store.Close()
	data, err := store.Read(b.Master(), b.name)
	if err != nil {
		return err
	}
	origins := func(key string) string {
		var list []string
		for _, port := range data.Ports[key] {
			origin := port.Origin
			if port.Flavor != "" {
				origin += "@" + port.Flavor
			}
			list = append(list, origin)
		}
		return strings.Join(list, " ")
	}
	phase := "committing"
	if b.dry {
		phase = "done"
		b.msg("Dry run mode, cleaning up and exiting")
		n := data.Count("tobuild")
		if n == 0 {
			b.msg("No packages would be built")
		} else {
			b.msg("Would build %d packages using %d builders", n, min(n, b.PrepareJobs))
			if !b.All || b.Verbose > 0 {
				b.msg("Ports to build: %s", origins("tobuild"))
			}
		}
	} else {
		for _, kind := range []string{"built", "failed", "skipped", "ignored", "inspected", "fetched"} {
			if list := origins(kind); list != "" {
				b.msg("%s%s ports: %s%s%s", b.ui.resultColor(kind), strings.ToUpper(kind[:1])+kind[1:], b.ui.Port, list, b.ui.Reset)
			}
		}
	}
	header := fmt.Sprintf("[%s] [%s] [%s] Time: %s", b.Master(), b.name, phase, build.Duration(data.Seconds()))
	if data.Total() == 0 {
		fmt.Println(header)
	} else {
		b.msg("%s", header)
		indent := "           "
		if b.dry {
			indent += "          "
		}
		b.ui.printCounters(os.Stdout, data.Summary, indent)
	}
	b.msg("Logs: %s", filepath.Join(root, b.Master(), b.name))
	return nil
}
