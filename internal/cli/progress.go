package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/engine"
)

type resourceUse struct {
	cpu, memory float64
	tmpfs       int64
}

// Statistics are sampled only on demand, outside the worker pool. A jail
// disappearing during a sample must never delay the build or hide its jobs.
func workerUsage(ctx context.Context, master string, pid int) map[string]resourceUse {
	usage := map[string]resourceUse{}
	if runtime.GOOS != "freebsd" {
		return usage
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	read := func(cmd string, args ...string) string {
		out, _ := exec.CommandContext(ctx, cmd, args...).Output()
		return string(out)
	}
	jails := map[string]string{}
	roots := map[string]string{}
	for line := range strings.Lines(read("/usr/sbin/jls", "-d", "name", "path")) {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		id, ok := strings.CutPrefix(strings.TrimSuffix(f[0], "-n"), master+"-job-")
		if !ok && pid > 0 {
			id, ok = strings.CutPrefix(f[0], fmt.Sprintf("pdgo_%d_", pid))
		}
		if !ok || build.Number(id) == 0 {
			continue
		}
		jails[f[0]] = id
		path := f[1]
		if filepath.Base(path) == "root" {
			path = filepath.Dir(path)
		}
		roots[path] = id
	}
	if len(jails) == 0 {
		return usage
	}
	for line := range strings.Lines(read("/bin/ps", "-axww", "-o", "jail=", "-o", "%cpu=", "-o", "%mem=")) {
		f := strings.Fields(line)
		if len(f) != 3 || jails[f[0]] == "" {
			continue
		}
		id := jails[f[0]]
		s := usage[id]
		cpu, _ := strconv.ParseFloat(f[1], 64)
		mem, _ := strconv.ParseFloat(f[2], 64)
		s.cpu += cpu
		s.memory += mem
		usage[id] = s
	}
	for line := range strings.Lines(read("/bin/df", "-k", "-t", "tmpfs")) {
		f := strings.Fields(line)
		if len(f) != 6 {
			continue
		}
		for path := f[5]; path != "/" && path != "."; path = filepath.Dir(path) {
			if id, ok := roots[path]; ok {
				s := usage[id]
				s.tmpfs += int64(build.Number(f[2])) * 1024
				usage[id] = s
				break
			}
		}
	}
	return usage
}

func showJobs(out io.Writer, jobs []build.Job, usage map[string]resourceUse, now int64) {
	var w *tabwriter.Writer
	duration := func(value string) string {
		started, e := strconv.ParseInt(value, 10, 64)
		if e != nil || started < 0 || started > now {
			return ""
		}
		return build.Duration(int(now - started))
	}
	for _, job := range jobs {
		phase := strings.TrimSuffix(job.Status, ":")
		if phase == "idle" || phase == "done" || phase == "" {
			continue
		}
		if w == nil {
			w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, " ID\tTOTAL\tORIGIN\t \tPKGNAME\tPHASE\tTIME\tTMPFS\tCPU%\tMEM%")
		}
		origin := job.Origin
		if job.Flavor != "" {
			origin += "@" + job.Flavor
		}
		cpu, mem, tmp := "", "", ""
		if s, ok := usage[job.ID]; ok {
			cpu, mem = fmt.Sprintf("%.1f%%", s.cpu), fmt.Sprintf("%.1f%%", s.memory)
			if s.tmpfs > 0 {
				n := float64(s.tmpfs)
				for _, unit := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
					if n < 1024 || unit == "TiB" {
						tmp = fmt.Sprintf("%.2f %s", n, unit)
						break
					}
					n /= 1024
				}
			}
		}
		fmt.Fprintf(w, "[%s]\t%s\t%s\t|\t%s\t%s\t%s\t%s\t%s\t%s\n", job.ID, duration(job.Started), origin, job.Package, phase, duration(job.Elapsed), tmp, cpu, mem)
	}
	if w != nil {
		w.Flush()
	}
}

func (b buildOptions) printProgress(ctx context.Context, root, url string, out io.Writer) {
	elapsed := build.Duration(int(time.Since(b.started).Seconds()))
	prefix := "[" + elapsed + "] "
	logs := filepath.Join(root, b.Master(), b.name)
	var data *build.Build
	if s, err := build.Open(root); err == nil {
		data, _ = s.Activity(b.Master(), b.name)
		s.Close()
	}
	phase := "preparing"
	if data != nil {
		phase, _, _ = strings.Cut(data.Status, ":")
		if phase == "index" || phase == "crashed" || phase == "stopped" {
			return
		}
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s[%s] [%s] [%s] Time: %s\n", prefix, b.Master(), b.name, phase, elapsed)
	if data != nil && data.Total() > 0 {
		b.ui.printCounters(&msg, data.Summary, strings.Repeat(" ", len(prefix)))
		showJobs(&msg, data.Jobs, workerUsage(ctx, b.Master(), os.Getpid()), engine.WorkerTime())
	}
	fmt.Fprintln(&msg, prefix+"Logs:", logs)
	if url != "" {
		fmt.Fprintf(&msg, "%sWWW: %s/build.html?mastername=%s&build=%s\n", prefix, url, b.Master(), strings.ReplaceAll(b.name, "+", "%2b"))
	}
	io.WriteString(out, msg.String())
}

func (ui terminal) printCounters(out io.Writer, b build.Summary, indent string) {
	fmt.Fprintf(out, "%sQueued: %d %sInspected: %d %sIgnored: %d %sBuilt: %d %sFailed: %d %sSkipped: %d %sFetched: %d %sRemaining: %d\n",
		indent, b.Total(), ui.Ignore, b.Count("inspected"), ui.Ignore, b.Count("ignored"), ui.Success, b.Count("built"),
		ui.Fail, b.Count("failed"), ui.Skip, b.Count("skipped"), ui.Fetched, b.Count("fetched"), ui.Reset, b.Remaining())
}
