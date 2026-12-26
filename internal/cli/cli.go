package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/web"
)

func console(ctx context.Context, opts config.Options, args []string) (int, error) {
	flags := flag.NewFlagSet("poudriere web", flag.ContinueOnError)
	root := flags.String("root", "", "bulk log directory (bypasses shell configuration)")
	addr := flags.String("listen", "127.0.0.1:8080", "HTTP listen address")
	export := flags.String("export", "", "write a standalone build report to a new file, or - for stdout")
	master := flags.String("master", "", "master name for --export")
	name := flags.String("build", "latest", "build name for --export")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 64, nil
	}
	if flags.NArg() != 0 {
		return 64, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *export != "" && *master == "" {
		return 64, errors.New("--export requires --master")
	}
	if *export == "" && (*master != "" || *name != "latest") {
		return 64, errors.New("--master and --build require --export")
	}
	if *export == "" && os.Geteuid() == 0 {
		return 1, errors.New("run the web console as an unprivileged user with read access to the logs")
	}
	if *root == "" {
		cfg, err := opts.Load()
		if err != nil {
			return 1, err
		}
		*root = filepath.Join(cfg.Data, "logs", "bulk")
	}
	store, err := build.Open(*root)
	if err != nil {
		return 1, err
	}
	defer store.Close()
	app, err := web.New(store)
	if err != nil {
		return 1, err
	}
	if *export != "" {
		if *export == "-" {
			return result(app.Export(os.Stdout, *master, *name))
		}
		f, err := os.OpenFile(*export, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return 1, err
		}
		err = app.Export(f, *master, *name)
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(*export)
		}
		return result(err)
	}
	srv := app.Listen(*addr)
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(os.Stderr, "Serving %s at http://%s\n", *root, ln.Addr())
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return result(err)
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return result(srv.Shutdown(timeout))
	}
}

func result(e error) (int, error) {
	if e != nil {
		return 1, e
	}
	return 0, nil
}
