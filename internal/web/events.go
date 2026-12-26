package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
	"unicode/utf8"
)

const tailSize = 128 << 10

func tail(f *os.File) (string, int64, error) {
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	start := max(0, st.Size()-tailSize)
	text, err := io.ReadAll(io.NewSectionReader(f, start, tailSize))
	// A writer can pause between bytes of a character. Keep the cursor
	// before that character so the next read includes its first byte.
	for i := max(0, len(text)-3); i < len(text); i++ {
		if utf8.RuneStart(text[i]) && !utf8.FullRune(text[i:]) {
			text = text[:i]
			break
		}
	}
	end := start + int64(len(text))
	if start > 0 {
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
	}
	return string(text), end, err
}

// A truncate and rewrite may be larger than the old log by the next
// poll. Only emit a delta if the overlapping bytes still agree.
func logDelta(last string, offset int64, text string, end int64) (string, bool) {
	overlap := int64(len(text)) - (end - offset)
	if end < offset || overlap < 0 || overlap > int64(len(last)) ||
		overlap == 0 && offset != 0 || text[:overlap] != last[int64(len(last))-overlap:] {
		return "", false
	}
	return text[overlap:], true
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	master, name, file := q.Get("mastername"), q.Get("build"), q.Get("file")
	if r.Method != "GET" {
		http.Error(w, "GET required", 405)
		return
	}
	if master == "" && (name != "" || file != "") {
		http.Error(w, "Missing mastername", 400)
		return
	}
	if file != "" && name == "" {
		http.Error(w, "Missing build", 400)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ctl := http.NewResponseController(w)
	send := func(kind string, payload any) error {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_ = ctl.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
			return err
		}
		return ctl.Flush()
	}
	var revision string
	var watch func() (snapshot, error)
	if file == "" {
		var stop func()
		watch, stop = s.subscribe(master, name)
		defer stop()
	}
	var previous os.FileInfo
	var offset int64
	var last string
	poll := func(first bool) error {
		if file == "" {
			next, err := watch()
			if err != nil {
				return err
			}
			if first || revision != next.Revision {
				revision = next.Revision
				if first {
					next.Changed = nil
				}
				return send("snapshot", next)
			}
			return nil
		}
		f, err := s.store.Log(master, name, file)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		same := !first && os.SameFile(previous, st)
		if same && st.Size() == previous.Size() && st.ModTime().Equal(previous.ModTime()) {
			return nil
		}
		text, end, err := tail(f)
		if err != nil {
			return err
		}
		chunk, continuous := logDelta(last, offset, text, end)
		previous, last, offset = st, text, end
		if !same || !continuous {
			return send("reset", text)
		}
		if len(chunk) == 0 {
			return nil
		}
		return send("append", chunk)
	}
	if err := poll(true); err != nil {
		http.NotFound(w, r)
		return
	}
	tick := time.NewTicker(s.interval)
	defer tick.Stop()
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	var missing time.Time
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if err := poll(!missing.IsZero()); err != nil {
				// An atomic directory switch or log rotation may temporarily
				// remove the file. Keep an established stream alive briefly.
				if !os.IsNotExist(err) || !missing.IsZero() && time.Since(missing) > 30*time.Second {
					return
				}
				if missing.IsZero() {
					missing = time.Now()
					if send("gone", nil) != nil {
						return
					}
				}
			} else {
				missing = time.Time{}
			}
		case <-heartbeat.C:
			if err := send("heartbeat", nil); err != nil {
				return
			}
		}
	}
}

// Active connections for the same stream share the revision query.
// Log cursors remain per connection since tails can diverge.
type snapshot struct {
	Revision string   `json:"revision"`
	Changed  []string `json:"changed,omitempty"`
}

type watcher struct {
	mu      sync.Mutex
	users   int
	checked time.Time
	last    snapshot
	event   int64
	err     error
}

type streamKey struct{ master, name string }

func (s *Server) subscribe(master, name string) (func() (snapshot, error), func()) {
	k := streamKey{master, name}
	s.mu.Lock()
	if s.watchers == nil {
		s.watchers = map[streamKey]*watcher{}
	}
	w := s.watchers[k]
	if w == nil {
		w = &watcher{}
		s.watchers[k] = w
	}
	w.users++
	s.mu.Unlock()
	poll := func() (snapshot, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if time.Since(w.checked) < s.interval/2 {
			return w.last, w.err
		}
		w.checked = time.Now()
		if id, changed, ok := s.store.Changes(master, name, w.event); ok {
			w.last = snapshot{Revision: fmt.Sprintf("db-%x", id), Changed: changed}
			w.err = nil
			w.event = id
		} else {
			rev, err := s.store.Revision(master, name)
			w.last = snapshot{Revision: fmt.Sprintf("%x", rev)}
			w.err = err
			w.event = 0
		}
		return w.last, w.err
	}
	return poll, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.users--
		if w.users == 0 {
			delete(s.watchers, k)
		}
	}
}
