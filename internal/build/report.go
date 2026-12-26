package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	"poudriere/internal/storage"
)

// Publish is the write side of the legacy report protocol. It is called by
// the builder under its existing locks, never by an HTTP request. In
// particular a resumed build must not inherit fields from old JSON files.
func Publish(kind, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer r.Close()
	switch kind {
	case "build":
		var b *Build
		if token(r) != "" {
			masterDir := filepath.Dir(path)
			store, e := Open(filepath.Dir(masterDir))
			if e != nil {
				return e
			}
			defer store.Close()
			b, _ = store.indexBuild(r, filepath.Base(masterDir), filepath.Base(path), true)
		}
		if b == nil {
			b = &Build{}
			b.Master = small(r, "mastername")
			b.Name = small(r, "buildname")
			if b.Name == "" {
				return errors.New("missing .poudriere.buildname")
			}
			readSummary(r, &b.Summary)
			if _, err = readDetails(r, b, true, true); err != nil {
				return err
			}
		}
		if err = publishJSON(r, ".data.json", b.Legacy()); err != nil {
			return err
		}
		return publishJSON(r, ".data.mini.json", b.Summary)
	case "jail", "top":
		return publishIndex(r, kind, nil)
	default:
		return fmt.Errorf("unknown report kind %q", kind)
	}
}

func (store *Store) mini(r *os.Root, name string, history map[string]indexedSummary) (Summary, any, bool) {
	name = resolve(r, name)
	b, err := dir(r, name)
	if err != nil {
		return Summary{}, nil, false
	}
	defer b.Close()
	h, ok := history[name]
	matched := ok && h.token == token(b)
	// An empty mini report means that JSON publication is disabled.
	// Use its presence as the opt-in, but read committed counters when
	// a database is available. Preserve unknown fields on legacy logs.
	if st, err := b.Lstat(".data.mini.json"); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return Summary{}, nil, matched
	}
	if matched {
		return h.Summary, h.Summary, true
	}
	if history == nil {
		if s, ok := store.indexSummary(b, filepath.Base(r.Name()), name); ok {
			return s, s, true
		}
	}
	var raw json.RawMessage
	var s Summary
	if !decode(b, ".data.mini.json", &raw) || json.Unmarshal(raw, &s) != nil || !Valid(s.Name) {
		return Summary{}, nil, false
	}
	return s, raw, false
}

// PublishMaster reuses the marker checks required by the compatibility
// exporter so history readers can skip the directory scan entirely.
func PublishMaster(path string, db *storage.DB) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(abs)
	if err != nil {
		return err
	}
	defer r.Close()
	return publishIndex(r, "jail", db)
}

func publishIndex(r *os.Root, kind string, writer *storage.DB) error {
	start := directoryStamp(r)
	complete, matched := true, 0
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return err
	}
	base := r.Name()
	if kind == "jail" {
		base = filepath.Dir(base)
	}
	store, err := Open(base)
	if err != nil {
		return err
	}
	defer store.Close()
	var history map[string]indexedSummary
	if kind == "jail" {
		history = store.indexHistory(filepath.Base(r.Name()))
	}
	index := map[string]any{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !Valid(name) || alias(name) {
			continue
		}
		if kind == "jail" {
			s, raw, known := store.mini(r, name, history)
			if known {
				matched++
			} else {
				complete = false
			}
			if raw != nil {
				index[s.Name] = raw
			}
			continue
		}
		m, err := dir(r, name)
		if err != nil {
			continue
		}
		s, raw, _ := store.mini(m, "latest", nil)
		m.Close()
		if raw != nil {
			index[name] = map[string]any{"latest": raw, "mastername": s.Master, "jailname": s.Jail, "ptname": s.Tree, "setname": s.Set, "started": s.Started, "ended": s.Ended, "status": s.Status}
		}
	}
	key := "masternames"
	if kind == "jail" {
		key = "builds"
		if s, raw, _ := store.mini(r, "latest", history); raw != nil && index[s.Name] != nil {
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
	complete = complete && history != nil && matched == len(history) && start == directoryStamp(r)
	if err = publish(r, ".data.json", append(buf, "\n}}\n"...)); err != nil || writer == nil {
		return err
	}
	stamp := ""
	if complete {
		stamp = directoryStamp(r)
	}
	_, err = writer.Exec("UPDATE history_state SET directory=? WHERE directory<>?", stamp, stamp)
	return err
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
	if _, ok := b.Snap["memory_bytes"]; ok {
		copy := *b
		copy.Snap = maps.Clone(b.Snap)
		delete(copy.Snap, "memory_bytes")
		b = &copy
	}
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
