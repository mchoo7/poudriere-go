package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
)

// Publish is the write side of the legacy report protocol. It is called by
// the builder under its existing locks, never by an HTTP request. In
// particular a resumed build must not inherit fields from old JSON files.
func Publish(kind, path string) error {
	r, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer r.Close()
	switch kind {
	case "build":
		b := &Build{}
		b.Master = small(r, "mastername")
		b.Name = small(r, "buildname")
		if b.Name == "" {
			return errors.New("missing .poudriere.buildname")
		}
		readSummary(r, &b.Summary)
		if _, err = readDetails(r, b, true, true); err != nil {
			return err
		}
		if err = publishJSON(r, ".data.json", b.Legacy()); err != nil {
			return err
		}
		return publishJSON(r, ".data.mini.json", b.Summary)
	case "jail", "top":
		return publishIndex(r, kind)
	default:
		return fmt.Errorf("unknown report kind %q", kind)
	}
}

func mini(r *os.Root, name string) (Summary, json.RawMessage) {
	b, err := dir(r, resolve(r, name))
	if err != nil {
		return Summary{}, nil
	}
	defer b.Close()
	var raw json.RawMessage
	var s Summary
	if !decode(b, ".data.mini.json", &raw) || json.Unmarshal(raw, &s) != nil || !Valid(s.Name) {
		return Summary{}, nil
	}
	return s, raw
}

func publishIndex(r *os.Root, kind string) error {
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return err
	}
	index := map[string]any{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !Valid(name) || alias(name) {
			continue
		}
		if kind == "jail" {
			if s, raw := mini(r, name); raw != nil {
				index[s.Name] = raw
			}
			continue
		}
		m, err := dir(r, name)
		if err != nil {
			continue
		}
		s, raw := mini(m, "latest")
		m.Close()
		if raw != nil {
			index[name] = map[string]any{"latest": raw, "mastername": s.Master, "jailname": s.Jail, "ptname": s.Tree, "setname": s.Set, "started": s.Started, "ended": s.Ended, "status": s.Status}
		}
	}
	key := "masternames"
	if kind == "jail" {
		key = "builds"
		if s, raw := mini(r, "latest"); raw != nil && index[s.Name] != nil {
			index["latest"] = s.Name
		}
	}
	// Existing jail index readers also consume the outer braces linewise.
	body, err := json.Marshal(index)
	if err != nil {
		return err
	}
	buf := []byte("{\"" + key + "\":{\n")
	buf = append(buf, body[1:len(body)-1]...)
	return publish(r, ".data.json", append(buf, "\n}}\n"...))
}

func publishJSON(r *os.Root, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return publish(r, name, append(data, '\n'))
}

// Avoid touching unchanged files. Consumers can safely keep an open
// descriptor during a rename, and use mtime for conditional requests.
func publish(r *os.Root, name string, data []byte) error {
	if old, err := regular(r, name); err == nil {
		prev, e := io.ReadAll(io.LimitReader(old, int64(len(data))+1))
		old.Close()
		if e == nil && bytes.Equal(data, prev) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.%d%%", name, os.Getpid(), time.Now().UnixNano())
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer r.Remove(tmp)
	_, err = f.Write(data)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return r.Rename(tmp, name)
}

// Legacy keeps required empty string fields in published reports. In
// particular, a crashed builder may have no elapsed time. The versioned
// API can omit that field, but existing report clients expect it to exist.
func (b *Build) Legacy() any {
	type port struct {
		*Port
		Elapsed *string `json:"elapsed,omitempty"`
		Reason  *string `json:"reason,omitempty"`
	}
	wire := struct {
		*Build
		Ports map[string][]port `json:"ports"`
	}{b, make(map[string][]port, len(b.Ports))}
	for kind, rows := range b.Ports {
		ports := make([]port, len(rows))
		for i := range rows {
			p := &rows[i]
			ports[i].Port = p
			switch kind {
			case "failed", "built":
				ports[i].Elapsed = &p.Elapsed
			case "ignored", "queued", "inspected":
				ports[i].Reason = &p.Reason
			}
		}
		wire.Ports[kind] = ports
	}
	return wire
}
