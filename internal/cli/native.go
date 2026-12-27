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
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/freebsd"
	"poudriere/internal/web"
)

type buildOptions struct {
	ui                                   terminal
	started                              time.Time
	fromList                             bool
	mount                                string
	buildHook                            bool
	dryJail, dryTree                     bool
	inputKind                            string
	named                                bool
	branch                               string
	interactive                          int
	hash, restricted                     bool
	overlays                             []string
	original, tryBroken, save, keepGoing bool
	noRecursive, configure, customPrefix bool
	config.Options
	freebsd.Selection
	name                    string
	jobs, noRepo            int
	dry, clean, cleanListed bool
}

func (b *buildOptions) list(path string) error {
	return readList(path, func(fields []string) {
		b.Origins = append(b.Origins, fields...)
	})
}

func readList(path string, add func([]string)) error {
	var in io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	scan := bufio.NewScanner(in)
	for scan.Scan() {
		line, _, _ := strings.Cut(scan.Text(), "#")
		if fields := strings.Fields(line); len(fields) != 0 {
			add(fields)
		}
	}
	return scan.Err()
}

func parseBuild(o config.Options, cmd string, args []string) (buildOptions, error) {
	b := buildOptions{Options: o, started: time.Now(), name: time.Now().Format("2006-01-02_15:04:05")}
	b.Tree = "default"
	b.ImplicitTree = true
	spec := "j:Np:vz:"
	switch cmd {
	case "bulk":
		spec += "ab:B:CcFf:HiIJ:knO:RrStTw"
	case "testport":
		spec += "b:B:ciIJ:kno:O:PSTw"
		b.Test = true
		b.Selection.Testport = true
	}
	var lists []string
	var jobError error
	rest, err := getopts(args, spec, func(k byte, v string) error {
		switch k {
		case 'j':
			b.Jail = v
			b.dryJail = b.dry
		case 'p':
			b.Tree = v
			b.ImplicitTree = false
			b.dryTree = b.dry
		case 'z':
			if v == "" {
				return errors.New("Empty set name")
			}
			b.Set = v
		case 'b':
			b.branch = v
		case 'H':
			b.hash = true
		case 'R':
			b.restricted = true
		case 'i':
			b.interactive = 1
		case 'I':
			b.interactive = 2
		case 'B':
			b.name = v
			b.named = true
		case 'a':
			b.All = true
		case 'c':
			if cmd == "testport" {
				b.configure = true
			} else {
				b.clean = true
			}
		case 'F':
			b.original = true
		case 'k':
			b.keepGoing = true
		case 'P':
			b.customPrefix = true
		case 'S':
			b.noRecursive = true
		case 'T':
			b.tryBroken = true
		case 'w':
			b.save = true
		case 'C':
			b.cleanListed = true
		case 't':
			b.Test = true
		case 'r':
			b.Recursive = true
		case 'n':
			b.dry = true
		case 'N':
			b.noRepo++
		case 'f':
			b.fromList = true
			lists = append(lists, v)
		case 'O':
			b.overlays = append(b.overlays, strings.Fields(v)...)
		case 'o':
			b.Origins = nil
			if v != "" {
				b.Origins = []string{v}
			}
		case 'v':
			b.Verbose++
		case 'J':
			n, p, split := strings.Cut(v, ":")
			if !split {
				p = n
			}
			b.jobs, _ = strconv.Atoi(n)
			b.PrepareJobs, _ = strconv.Atoi(p)
			if b.jobs < 1 || b.jobs > 999 || b.PrepareJobs < 1 || b.PrepareJobs > 999 {
				jobError = fmt.Errorf("invalid -J %q", v)
			}
		}
		return nil
	})
	if err != nil {
		return b, err
	}
	if b.Jail == "" {
		b.inputKind = "jail"
		if cmd == "testport" && len(b.Origins) == 0 && len(rest) != 1 {
			b.inputKind = "usage"
		}
		return b, errors.New("missing -j")
	}
	if !build.Valid(b.Jail) || !build.Valid(b.Tree) || b.Set != "" && !build.Valid(b.Set) || !build.ValidBuildName(b.name) {
		return b, errors.New("specify -j and valid jail, tree, set and build names")
	}
	if jobError != nil {
		b.inputKind = "jobs"
		return b, jobError
	}
	if b.All && (len(rest) > 0 || len(lists) > 0) || len(rest) > 0 && len(lists) > 0 {
		if len(rest) > 0 {
			if b.All {
				b.inputKind = "packages"
				return b, errors.New("cannot combine -a with port arguments")
			}
			b.inputKind = "packages"
			return b, errors.New("cannot combine -f with port arguments")
		}
		return b, errors.New("specify only one of -a, -f or port arguments")
	}
	for _, path := range lists {
		if err := b.list(path); err != nil {
			b.inputKind = "packages"
			return b, fmt.Errorf("no such list of packages: %s", path)
		}
	}
	if cmd != "testport" || len(b.Origins) == 0 {
		for _, arg := range rest {
			if cmd == "bulk" {
				b.Origins = append(b.Origins, strings.Fields(arg)...)
			} else {
				b.Origins = append(b.Origins, arg)
			}
		}
	}
	if cmd == "testport" && len(b.Origins) == 1 {
		// Strip a stray slash from the port directory, before its selectors.
		origin := strings.TrimPrefix(b.Origins[0], "/")
		i := strings.IndexAny(origin, "@~")
		if i < 0 {
			i = len(origin)
		}
		b.Origins[0] = strings.TrimSuffix(origin[:i], "/") + origin[i:]
	}
	if cmd == "repo" && len(rest) > 0 || cmd == "testport" && len(b.Origins) != 1 || cmd == "bulk" && !b.All && len(b.Origins) == 0 {
		if cmd == "bulk" {
			b.inputKind = "packages"
			return b, errors.New("no packages specified")
		}
		b.inputKind = "usage"
		return b, fmt.Errorf("invalid number of ports for %s", cmd)
	}
	return b, nil
}

func native(ctx context.Context, o config.Options, cmd string, args, names []string) (int, error) {
	b, err := parseBuild(o, cmd, args)
	if optionError(err) {
		return usageError(cmd, err)
	}
	if err != nil && b.inputKind == "" {
		return 64, err
	}
	inputError := err
	cfg, err := b.Load()
	if err != nil {
		return 1, err
	}
	b.ui = terminal(cfg.Colors)
	auto := len(names) == 1 && names[0] == "auto"
	if b.Jail == "" {
		if b.inputKind == "usage" {
			return usageError(cmd, nil)
		}
		return b.ui.requireJail(cmd, b.dry)
	}
	if auto {
		if absent(cfg.Registry, "jails", b.Jail) {
			return b.ui.missingJailAt(cmd, b.Jail, b.dryJail)
		}
		if !b.ImplicitTree && absent(cfg.Registry, "ports", b.Tree) {
			return b.ui.missingTree(cmd, b.Tree, b.dryTree)
		}
	}
	if b.dry && cfg.FlatRepo {
		return b.ui.diagnostic(1, cmd, "dry runs require ATOMIC_PACKAGE_REPOSITORY=yes", false)
	}
	if auto && cmd == "repo" {
		b.mount = masterMount(cfg, b.Master(), b.dry)
		present, err := hasPackages(cfg.PackageDir(b.Master()))
		if err != nil {
			return 1, err
		}
		if !present {
			message(time.Now(), "No packages exist for %s", b.Master())
			return 0, nil
		}
	}
	if auto && needsDaemon() {
		return forward(ctx, cfg, cmd, args, b.dry)
	}
	if auto && cmd != "repo" {
		b.mount = masterMount(cfg, b.Master(), b.dry)
	}
	if inputError != nil {
		if b.inputKind == "jobs" {
			return 64, inputError
		}
		if b.inputKind == "usage" {
			return usageError(cmd, nil)
		}
		return b.ui.diagnostic(64, cmd, inputError.Error(), b.dry)
	}
	if cmd == "testport" {
		// testport requires a single flavor, including in dry-run mode.
		// Reject invalid selections before creating any build state.
		spec, _, _ := strings.Cut(b.Origins[0], "~")
		const multiple = "use 'bulk -t' to test multiple flavors"
		if strings.HasSuffix(spec, "@all") {
			return b.ui.diagnostic(1, cmd, multiple, b.dry)
		}
		if cfg.FlavorDefaultAll {
			return b.ui.diagnostic(1, cmd, "FLAVOR_DEFAULT_ALL is set, "+multiple, b.dry)
		}
	}
	if !b.named {
		b.name = cfg.BuildName
		if b.name == "" {
			b.name, err = formatTime(cfg.BuildNameFormat, time.Now(), true)
		}
		if err != nil {
			return 1, err
		}
		if !build.ValidBuildName(b.name) {
			return 1, errors.New("invalid BUILDNAME_FORMAT")
		}
	}
	cfg.Hash = cfg.Hash || b.hash
	cfg.Restricted = cfg.Restricted || b.restricted
	if b.branch != "" {
		cfg.FetchBranch = b.branch
	}
	if branch := cfg.FetchBranch; branch != "" && branch != "latest" && branch != "quarterly" && !strings.HasPrefix(branch, "release") && !strings.Contains(branch, ":") {
		return 1, fmt.Errorf("Invalid branch name for package fetching: %s", branch)
	}
	n := b.jobs
	if n == 0 {
		n = len(names)
		if auto {
			n = cfg.Workers
			if n == 0 {
				n = runtime.NumCPU()
			}
		}
	}
	if n < 1 || n > 999 || !auto && n > len(names) {
		return 64, errors.New("invalid -J or too few configured builders")
	}
	if b.PrepareJobs == 0 {
		b.PrepareJobs = cfg.PrepareJobs
	}
	if b.PrepareJobs == 0 {
		b.PrepareJobs = n * 5 / 4
	}
	if b.PrepareJobs < 1 || b.PrepareJobs > 1248 {
		return 64, errors.New("invalid preparation job limit")
	}
	b.DefaultAll = cfg.FlavorDefaultAll && cmd == "bulk"
	var pool *freebsd.Pool
	if auto {
		pool, err = freebsd.RegisteredPool(b.Options, cfg, n)
	} else {
		pool, err = freebsd.NewPool(names)
	}
	if err != nil {
		return 69, err
	}
	defer pool.Close()
	if auto {
		guard, e := sharedStartup(cfg.SharedLockDir, b.Master())
		if errors.Is(e, syscall.EWOULDBLOCK) {
			return b.ui.diagnostic(1, cmd, "jail already running: "+b.Master(), b.dry)
		}
		if e != nil {
			return 1, e
		}
		defer guard.Close()
		var finish func()
		ctx, finish, err = coordinate(ctx, cfg.Data, b.Master())
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return b.ui.diagnostic(1, cmd, "jail already running: "+b.Master(), b.dry)
		}
		if err != nil {
			return 1, err
		}
		defer finish()
		if err = pool.Recover(ctx); err != nil {
			return 1, err
		}
		if active, e := freebsd.MasterRunning(ctx, b.Master()); e != nil {
			return 1, e
		} else if active {
			return b.ui.diagnostic(1, cmd, "jail already running: "+b.Master(), b.dry)
		}
	}
	if !auto && b.interactive != 0 {
		return 64, errors.New("interactive builds require registered jails")
	}
	pool.Selectors = b.Options
	pool.Interactive = b.interactive
	if !auto {
		pool.Limits = cfg.Limits
	}
	pool.OriginalOnly = b.original
	pool.KeepGoing = b.keepGoing || cfg.NonFatalQA || b.All && b.Test
	pool.TryBroken = b.tryBroken
	pool.CustomPrefix = b.customPrefix
	if b.save || cfg.SaveWork {
		pool.SaveWork = filepath.Join(cfg.Data, "wrkdirs", b.Master(), b.Tree)
		pool.WorkFormat = cfg.WorkFormat
	}
	if b.configure && !b.dry {
		argv := []string{"-cn", "-j", b.Jail, "-p", b.Tree}
		if b.Set != "" {
			argv = append(argv, "-z", b.Set)
		}
		if rc, e := options(ctx, o, append(argv, b.Origins...)); rc != 0 || e != nil {
			return rc, e
		}
		if e := pool.LoadOptions(b.Options, cfg.Registry); e != nil {
			return 1, e
		}
	}
	run := engine.Run{
		Root: filepath.Join(cfg.Data, "logs", "bulk"), Jail: b.Jail, Tree: b.Tree, Set: b.Set, Name: b.name,
		Workers: n, Started: b.started,
		RunOptions: engine.RunOptions{
			Exclusive: cfg.Exclusive, Boost: cfg.Boost, TimestampLogs: cfg.TimestampLogs,
			JSONInterval: cfg.JSONInterval, DisableJSON: cfg.JSONInterval == 0,
		},
	}
	if auto {
		run.Repository.Recover = pool.RecoverPublication
		if err = run.Recover(b.Master()); err != nil {
			return 1, err
		}
	}
	b.buildHook = cmd == "bulk" || cmd == "testport"
	if b.buildHook && !b.dry {
		defer b.watchInfo(ctx, run.Root, cfg.URL)()
	}
	if cmd != "repo" {
		if err := pool.Trees(cfg.Registry, b.overlays); err != nil {
			return 1, err
		}
	}
	code := 0
	if cmd == "bulk" {
		if err = b.hooks(ctx, cfg, cfg.PackageDir(b.Master()))("bulk", 0, "start"); err != nil {
			return 1, err
		}
	}
	err = b.withMaster(ctx, pool, cfg, func() error {
		var e error
		code, e = b.execute(ctx, pool, cfg, cmd, auto, run)
		return e
	})
	if err != nil {
		if code == 0 {
			code = 1
		}
		if cmd == "bulk" {
			err = errors.Join(err, b.hooks(ctx, cfg, cfg.PackageDir(b.Master()))("bulk", 0, "crashed"))
		}
	}
	return code, err
}

func (b buildOptions) reindex(ctx context.Context, pool *freebsd.Pool, cfg config.Settings, auto bool) (code int, resultErr error) {
	if !auto {
		return result(pool.Repo(ctx))
	}
	tx, e := pool.Repository(ctx, fmt.Sprintf("repo-%d", time.Now().UnixNano()), true)
	if e != nil {
		return 1, e
	}
	defer func() { resultErr = errors.Join(resultErr, tx.Close()) }()
	ok, e := tx.Reindex()
	if e != nil {
		return 1, e
	}
	if !ok {
		return 1, fmt.Errorf("no published repository for %s", b.Master())
	}
	pool.UseRepository(tx)
	hook := b.hooks(ctx, cfg, tx.Path())
	if e = pool.BuildRepo(ctx, hook); e != nil {
		return 1, e
	}
	if b.noRepo < 2 {
		g, _ := engine.Plan(nil)
		if e = tx.Publish(ctx, g, nil); e != nil {
			return 1, e
		}
		return result(hook("pkgrepo", 0, "publish", tx.PublishedPath()))
	}
	return 0, nil
}

// Publication changes the package path observed by the final hooks.
// Keep both closures over the same path as the staged generation moves.
func (b buildOptions) publication(ctx context.Context, pool *freebsd.Pool, cfg config.Settings, cmd string, repo *freebsd.Repository, run *engine.Run) {
	packages := "/packages"
	if repo != nil {
		packages = repo.Path()
	}
	plan := run.FullPlan
	pool.Hook = b.hooks(ctx, cfg, packages)
	run.Hook = func(name string, id int, args ...string) error {
		if name == "bulk" && (cmd != "bulk" || args[0] != "done") {
			return nil
		}
		if name == "pkgrepo" && args[0] == "publish" || name == "bulk" {
			return b.hooks(ctx, cfg, packages)(name, id, args...)
		}
		return pool.Hook(name, id, args...)
	}

	if repo != nil && !b.dry {
		run.Repository.Verify = repo.Archives
		run.Repository.DiscardOutput = repo.DiscardOutput
	}
	run.SkipCommitOnFailure = !cfg.CommitOnFailure
	run.Repository.Publish = func(ctx context.Context, built map[string]bool) error {
		empty := false
		if repo != nil {
			items, e := os.ReadDir(filepath.Join(packages, "All"))
			if e != nil && !os.IsNotExist(e) {
				return e
			}
			empty = len(items) == 0
			if empty && repo.Testport {
				return nil
			}
		}
		if repo != nil && cfg.Restricted {
			if err := repo.CleanRestricted(plan, built); err != nil {
				return err
			}
		}
		if b.noRepo == 0 && !empty {
			if err := pool.BuildRepo(ctx, run.Hook); err != nil {
				return err
			}
		}
		if repo != nil && b.noRepo < 2 {
			if err := repo.Publish(ctx, plan, built); err != nil {
				return err
			}
			packages = repo.PublishedPath()
			if run.Testport {
				pool.UsePublishedRepository(repo)
			}
			logdir := filepath.Join(run.Root, b.Master(), b.name)
			link, err := filepath.Rel(logdir, packages)
			if err != nil {
				return err
			}
			if err = os.Symlink(link, filepath.Join(logdir, "packages")); err != nil && !os.IsExist(err) {
				return err
			}
			return run.Hook("pkgrepo", 0, "publish", packages)
		}
		return nil
	}
}

func (b buildOptions) prepareRepository(repo *freebsd.Repository, pool *freebsd.Pool, cfg config.Settings, run *engine.Run) (*engine.Graph, error) {
	plan := run.FullPlan
	repo.DeleteUnqueued = cfg.DeleteUnqueued == "always" || cfg.DeleteUnqueued == "yes" && (b.All || b.fromList && !b.Test && !b.cleanListed)
	repo.SkipRecursive = b.Selection.SkipRecursive
	repo.CheckDeps = cfg.CheckDeps
	repo.Message = b.msg
	repo.Original = run.Original
	repo.Force = cfg.Force
	repo.Testport = run.Testport
	pool.Testport = repo.Testport
	pool.UsePlan(plan)
	force := map[string]bool{}
	if b.cleanListed {
		for _, v := range b.Origins {
			origin, _, _ := strings.Cut(v, "~")
			force[origin] = true
		}
	}
	var pending *engine.Graph
	err := hookStage(pool.Hook, "delete_old_pkgs", func() (err error) {
		pending, err = repo.Prepare(plan, force, b.clean || b.cleanListed && b.All, b.dry)
		return err
	})
	if err != nil {
		return nil, err
	}
	repo.Describe(plan, pending, run)
	pool.UseRepository(repo)
	return pending, nil
}

func (b buildOptions) execute(ctx context.Context, pool *freebsd.Pool, cfg config.Settings, cmd string, auto bool, run engine.Run) (code int, resultErr error) {
	n := run.Workers
	if cmd == "repo" {
		return b.reindex(ctx, pool, cfg, auto)
	}
	if !auto && (b.noRepo > 1 || b.clean || b.cleanListed) {
		return 64, errors.New("repository controls require automatic builders")
	}
	start := b.hooks(ctx, cfg, cfg.PackageDir(b.Master()))
	if run.DisableJSON {
		b.msg("HTML UI updates are disabled by HTML_JSON_UPDATE_INTERVAL being 0")
	}
	b.msg("Gathering ports metadata")
	pool.Hook = start
	b.OnMove = func(from, to string) {
		b.ui.notice("["+build.Duration(int(time.Since(b.started).Seconds()))+"]", b.ui.Warn, "Warning", fmt.Sprintf("MOVED: %s renamed to %s", from, to), b.dry)
	}
	run.RunnerEnterDelay, run.RunnerExitDelay, run.QueueReadDelay = cfg.RunnerEnterDelay, cfg.RunnerExitDelay, cfg.QueueReadDelay
	run.Dry = b.dry
	run.NoCommit = b.noRepo >= 2
	run.Testport = cmd == "testport"
	run.Overlays = b.overlays
	run.Reporter.Write = func(w io.Writer) error { return web.BuildReport(w, run.Root, b.Master(), b.name, cfg.Hosted, cfg.URL) }
	b.Selection.SkipRecursive = b.noRecursive || cfg.SkipRecursive
	b.Selection.Clean, b.Selection.CleanListed = b.clean, b.cleanListed
	inputs, err := pool.BuildInputs(b.Selection)
	if err != nil {
		return 1, err
	}
	run.Inputs = inputs
	finishPlanning, err := run.BeginPlanning()
	if err != nil {
		return 1, err
	}
	defer func() {
		if err := finishPlanning(ctx, resultErr); err != nil {
			resultErr = errors.Join(resultErr, err)
			if code == 0 {
				code = 1
			}
		}
	}()
	plan, err := pool.Plan(ctx, b.Selection)
	if err != nil {
		reason := "Fatal errors encountered gathering ports metadata"
		if strings.Contains(err.Error(), "dependency") {
			reason = "Fatal errors encountered calculating dependencies"
		}
		return 1, errors.Join(err, run.PlanningFailed(ctx, reason))
	}
	run.Original, err = run.Legacy(plan)
	if err != nil {
		return 1, err
	}
	b.msg("Sanity checking the repository")
	repo, err := pool.Repository(ctx, b.name, b.dry)
	if err != nil {
		return 1, err
	}
	g := plan
	run.FullPlan = plan
	run.BoostValue = cfg.BoostValue
	if repo != nil {
		defer repo.Close()
		g, err = b.prepareRepository(repo, pool, cfg, &run)
		if err != nil {
			return 1, err
		}
	}
	pool.LogDir = filepath.Join(run.Root, b.Master(), b.name)
	pool.Version = packageName + "-" + version
	run.GitHash, run.GitDirty = pool.GitInfo(ctx)
	pool.GitHash, pool.GitDirty = run.GitHash, run.GitDirty
	run.LogsForIgnored = cfg.LogsForIgnored
	run.TrackRemaining = cfg.TrackRemaining
	run.ClassifyFailure = cfg.ClassifyFailure
	if cmd == "testport" && cfg.Portlint && !b.dry {
		if _, err := exec.LookPath("portlint"); err != nil {
			return 2, errors.New("First install portlint if you want USE_PORTLINT to work as expected")
		}
	}
	ignoredTarget, lostBuilder := false, false
	run.Reporter.Progress = func(id int, t engine.Task, o engine.Outcome) {
		if t.Test && o.Result == "ignored" {
			ignoredTarget = true
		}
		if o.LostCompletion() {
			lostBuilder = true
		}
		b.progress(id, t, o)
	}
	if auto && !b.dry {
		run.Builders.Start = pool.StartBuilders
		run.Builders.Close = pool.PrepareBuilders(g.Len() > 1)
	}
	b.publication(ctx, pool, cfg, cmd, repo, &run)
	if !b.dry {
		size := g.Len()
		if run.Original != nil {
			size -= len(run.Original.Results)
		}
		if size > 0 {
			b.msg("Building %d packages using up to %d builders", size, min(size, n))
			if runtime.GOOS == "freebsd" {
				b.msg("Hit CTRL+t at any time to see build progress and stats")
			}
		} else {
			b.msg("No packages to build")
		}
	}
	count, err := g.Execute(ctx, run, pool.Build)
	if err != nil {
		return 1, err
	}
	if err = b.summary(run.Root); err != nil {
		return 1, err
	}
	if b.dry {
		return 0, nil
	}
	if lostBuilder {
		return 70, nil
	}
	if cmd == "testport" && (ignoredTarget || count > 0) {
		return 1, nil
	}
	if count == 0 && cmd == "bulk" && b.interactive != 0 {
		return result(pool.EnterBulk(ctx))
	}
	return count, nil
}
