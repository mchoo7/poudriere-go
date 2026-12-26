package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"time"

	"poudriere/internal/ucl"
)

// Read complete, bounded lines away from the queue loop. Persistent clients
// can wait between operations without blocking scheduling or other clients.
type queueClient struct {
	conn   *net.UnixConn
	in     *bufio.Reader
	line   string
	resume chan bool
}

func readClient(ctx context.Context, conn *net.UnixConn, requests chan<- *queueClient) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	client := &queueClient{conn: conn, in: bufio.NewReaderSize(conn, 65536), resume: make(chan bool, 1)}
	for {
		conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		line, err := client.in.ReadSlice('\n')
		if err != nil {
			return
		}
		client.line = string(line)
		select {
		case requests <- client:
		case <-ctx.Done():
			return
		}
		select {
		case again := <-client.resume:
			if !again {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

type queueRequest struct {
	kind, name, args string
	keep             bool
	failure          string
}

func parseRequest(line string) queueRequest {
	var q queueRequest
	fail := func(reason string) queueRequest { return queueRequest{keep: q.keep, failure: reason} }
	data, err := ucl.QueueData([]byte(line))
	if err != nil {
		return fail("Invalid request")
	}
	doc, err := daemonFields(data)
	if err != nil {
		return fail("Invalid request")
	}
	// The reference checks keep even when it rejects the command.
	for _, f := range doc {
		if strings.EqualFold(f.key, "keep") {
			q.keep = string(f.raw) == "true"
			break
		}
	}
	fields := map[string]string{}
	for _, f := range doc {
		k := strings.ToLower(f.key)
		if _, dup := fields[k]; dup {
			return fail("Invalid request")
		}
		if k == "log" {
			return fail("Client-supplied log paths are not supported")
		}
		if k == "keep" && f.raw[0] != '[' && f.raw[0] != '{' {
			fields[k] = ""
			continue
		}
		var text string
		if f.raw[0] != '"' || json.Unmarshal(f.raw, &text) != nil {
			return fail("Expecting a string for the " + k)
		}
		fields[k] = text
	}
	for key, val := range fields {
		if strings.ContainsAny(val, "\x00\r\n") {
			return fail("Invalid request")
		}
		switch key {
		case "operation", "command":
			if q.kind != "" || !validName(val) || strings.HasPrefix(val, "-") {
				return fail("Invalid request")
			}
			q.kind, q.name = key, val
		case "arguments":
			q.args = val
		case "keep":
		default:
			return fail("Invalid request")
		}
	}
	if q.kind == "" {
		return fail("No command specified")
	}
	return q
}

func queuedCommand(name string) bool {
	switch name {
	case "audit", "bulk", "distclean", "image", "jail", "logclean", "ports", "pkgclean", "repo", "status", "testport", "version":
		return true
	}
	return false
}
