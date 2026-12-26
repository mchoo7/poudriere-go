package cli

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/freebsd"
)

//go:embed status.txt
var statusUsage string

// status reads both active builds and standalone log mirrors.
func status(o config.Options, args []string) (int, error) {
	flags := map[byte]bool{}
	var pattern string
	_, err := getopts(args, "abB:cfHj:lp:rz:", func(k byte, v string) error {
		switch k {
		case 'a':
			pattern = "*"
			flags['a'] = true
		case 'B':
			pattern = v
		case 'j':
			o.Jail = v
		case 'p':
			o.Tree = v
		case 'z':
			o.Set = v
		default:
			flags[k] = true
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Print(statusUsage)
		return 64, nil
	}
	if flags['r'] && flags['b'] {
		fmt.Print(statusUsage)
		return 64, nil
	}
	showFinished := flags['a'] || flags['f'] || flags['r'] || pattern != ""
	cfg, err := o.Load()
	if err != nil {
		return 1, err
	}
	ui := terminal(cfg.Colors)
	if !flags['H'] && pattern != "" && pattern != "latest" && pattern != "latest-done" {
		ui.notice("=>>", ui.Warn, "Warning", "Looking up all matching builds. This may take a while.", false)
	}
	root := filepath.Join(cfg.Data, "logs", "bulk")
	store, err := build.Open(root)
	if os.IsNotExist(err) {
		ui.notice("=>>", ui.Error, "Error", fmt.Sprintf("/usr/local/share/poudriere/status.sh:for_each_build:11:Log path %s does not exist.", root), false)
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	defer store.Close()
	all := pattern != "" && pattern != "latest"
	list, err := store.List(all)
	if err != nil {
		return 1, err
	}
	slices.SortStableFunc(list, func(a, b build.Summary) int {
		return cmp.Or(cmp.Compare(a.Set, b.Set), cmp.Compare(a.Tree, b.Tree), cmp.Compare(a.Jail, b.Jail), cmp.Compare(a.Name, b.Name))
	})
	header := "SET\tPORTS\tJAIL\tBUILD\tSTATUS\tQUEUE\tINSPECT\tIGNORE\tBUILT\tFAIL\tSKIP\tFETCH\tREMAIN\tTIME"
	useURL := cfg.URL != "" && !flags['l']
	if flags['c'] {
		header = "SET\tPORTS\tJAIL\tBUILD\tSTATUS\tQ\tIN\tIG\tB\tF\tS\tP\tR\tTIME"
	} else if useURL {
		header += "\tURL"
	} else {
		header += "\tLOGS"
	}
	var lines []string
	for _, b := range list {
		if !showFinished && !b.Active() {
			continue
		}
		if o.Jail != "" && o.Jail != b.Jail || o.Tree != "" && o.Tree != b.Tree || o.Set != "" && o.Set != b.Set {
			continue
		}
		pid := 0
		if runtime.GOOS == "freebsd" && b.Active() && (!showFinished || flags['b']) {
			pid = coordinatorPID(cfg.Data, b.Master)
			if !showFinished && pid == 0 {
				if store.Managed(b.Master, b.Name) {
					continue
				}
				active, e := freebsd.MasterRunning(context.Background(), b.Master)
				if e != nil || !active {
					continue
				}
			}
		}
		if pattern == "latest-done" {
			done, err := store.Summary(b.Master, pattern)
			if err != nil || done.Name != b.Name {
				continue
			}
		} else if pattern != "" && pattern != "latest" {
			if ok, _ := filepath.Match(pattern, b.Name); !ok {
				continue
			}
		}
		elapsed := elapsedTime(store.StatusTimes(b))
		buildURL := cfg.URL + "/build.html?mastername=" + b.Master + "&build=" + strings.ReplaceAll(b.Name, "+", "%2b")
		if flags['b'] || flags['r'] {
			read := store.Read
			if flags['b'] {
				read = store.Activity
			}
			full, err := read(b.Master, b.Name)
			if err != nil {
				return 1, err
			}
			if !flags['b'] {
				for _, k := range []string{"built", "failed", "skipped", "ignored", "inspected", "fetched"} {
					var origins []string
					for _, p := range full.Ports[k] {
						v := p.Origin
						if p.Flavor != "" {
							v += "@" + p.Flavor
						}
						if k == "failed" {
							v += ":" + p.Phase
						}
						origins = append(origins, v)
					}
					if k == "skipped" {
						slices.Sort(origins)
						origins = slices.Compact(origins)
					}
					if len(origins) > 0 {
						fmt.Printf("=>> %s ports: %s\n", strings.ToUpper(k[:1])+k[1:], strings.Join(origins, " "))
					}
				}
			}
			out := os.Stdout
			if flags['b'] {
				out = os.Stderr
			}
			state, _, _ := strings.Cut(b.Status, ":")
			if b.Count("queued") != 0 {
				fmt.Fprint(out, "=>> ")
			}
			fmt.Fprintf(out, "[%s] [%s] [%s] Time: %s\n", b.Master, b.Name, state, elapsed)
			if b.Count("queued") != 0 {
				ui.printCounters(out, b, "    ")
				if flags['b'] && b.Active() {
					showJobs(out, full.Jobs, workerUsage(context.Background(), b.Master, pid), engine.WorkerTime())
				}
			}
			fmt.Fprintln(out, "=>> Logs:", filepath.Join(root, b.Master, b.Name))
			if cfg.URL != "" {
				fmt.Fprintln(out, "=>> WWW:", buildURL)
			}
			continue
		}
		phase := strings.SplitN(strings.TrimPrefix(b.Status, "stopped:"), ":", 3)
		row := []string{cmp.Or(b.Set, "-"), b.Tree, b.Jail, b.Name, strings.TrimSuffix(strings.Join(phase[:min(2, len(phase))], ":"), ":")}
		for _, key := range []string{"queued", "inspected", "ignored", "built", "failed", "skipped", "fetched"} {
			row = append(row, cmp.Or(b.Stats[key], "0"))
		}
		row = append(row, fmt.Sprint(b.Remaining()), elapsed)
		if !flags['c'] {
			link := filepath.Join(root, b.Master, b.Name)
			if useURL {
				link = buildURL
			}
			row = append(row, link)
		}
		lines = append(lines, strings.Join(row, "\t"))
	}
	if flags['b'] || flags['r'] {
		return 0, nil
	}
	if flags['H'] {
		for _, line := range lines {
			fmt.Println(line)
		}
		return 0, nil
	}
	if len(lines) == 0 {
		noBuilds(showFinished)
		return 0, nil
	}
	return result(display(header, lines, false))
}

func noBuilds(finished bool) {
	if finished {
		fmt.Println("=>> No matching builds found.")
	} else {
		fmt.Println("=>> No running builds. Use -a or -f to show finished builds.")
	}
}
func elapsedTime(b build.Summary) string {
	n := b.Seconds()
	elapsed := build.Duration(n % 86400)
	if n >= 86400 {
		elapsed = fmt.Sprintf("%dD:%s", n/86400, elapsed)
	}
	return elapsed
}

// The quiet flag suppresses printing the header, but the header still
// contributes to column widths. Only numeric status columns align right.
func display(header string, lines []string, quiet bool) error {
	rows := make([][]string, 1, len(lines)+1)
	rows[0] = strings.Split(header, "\t")
	width := make([]int, len(rows[0]))
	for _, line := range lines {
		rows = append(rows, strings.SplitN(line, "\t", len(width)))
	}
	for _, row := range rows {
		for i, field := range row {
			width[i] = max(width[i], len(field))
		}
	}
	if quiet {
		rows = rows[1:]
	}
	for _, row := range rows {
		var out strings.Builder
		for i, value := range row {
			if i > 0 {
				out.WriteByte(' ')
			}
			w := -width[i]
			if len(width) >= 14 && i >= 5 && i <= 12 {
				w = -w
			}
			if i == len(row)-1 {
				w = 0
			}
			fmt.Fprintf(&out, "%*s", w, value)
		}
		if _, err := fmt.Fprintln(os.Stdout, out.String()); err != nil {
			return err
		}
	}
	return nil
}
