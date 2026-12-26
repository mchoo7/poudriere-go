package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"syscall"

	"poudriere/internal/config"
)

// The shell dispatcher submits the command's original arguments, before
// getopts shifts them. The server checks the connecting user's credentials
// and executes the job with its own trusted configuration.
func needsDaemon() bool {
	return runtime.GOOS == "freebsd" && os.Geteuid() != 0
}

func forward(ctx context.Context, cfg config.Settings, cmd string, args []string, dry bool) (int, error) {
	if os.Getenv("_POUDRIERE_QUEUED") == "1" {
		return 1, errors.New("queued command requires a privileged daemon")
	}
	for _, arg := range args {
		if strings.ContainsAny(arg, "\r\n\x00") {
			return 64, errors.New("invalid queue argument")
		}
	}
	// JSON is a subset of UCL. Encode user input as a single string even
	// if a port argument contains UCL punctuation.
	payload, err := json.Marshal(struct {
		Command   string `json:"command"`
		Arguments string `json:"arguments"`
	}{cmd, strings.Join(args, " ")})
	if err != nil {
		return 1, err
	}
	err = exchange(ctx, cfg.QueueSocket, string(payload), os.Stdout)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return terminal(cfg.Colors).diagnostic(1, cmd, "maybe_run_queued:12", "This command requires root or poudriered running", dry)
	}
	return result(err)
}

func queue(ctx context.Context, o config.Options, args []string) (int, error) {
	if len(args) == 0 {
		fmt.Println("poudriere queue poudriere_command")
		return 64, nil
	}
	for _, arg := range args {
		if strings.ContainsAny(arg, ";\r\n\x00") {
			return 64, errors.New("invalid queue argument")
		}
	}
	cfg, err := o.Load()
	if err != nil {
		return 1, err
	}
	var request string
	switch args[0] {
	case "bulk", "testport":
		request = "command = " + args[0] + "; arguments = " + strings.Join(args[1:], " ") + ";"
	case "reload", "status", "quit", "list":
		request = "operation = " + args[0] + ";"
	default:
		return terminal(cfg.Colors).diagnostic(1, "queue", "48", args[0]+" command cannot be queued", false)
	}
	return result(exchange(ctx, cfg.QueueSocket, request, os.Stdout))
}

// The daemon reads a single UCL line then closes the stream after replying.
func exchange(ctx context.Context, socket, request string, out io.Writer) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err := io.WriteString(conn, request+"\n"); err != nil {
		return err
	}
	// poudriered may have consumed the newline and closed its end
	// before FreeBSD processes shutdown(SHUT_WR). Its reply is buffered.
	if err := conn.(*net.UnixConn).CloseWrite(); err != nil && !errors.Is(err, syscall.ENOTCONN) {
		return err
	}
	_, err = io.Copy(out, conn)
	return err
}
