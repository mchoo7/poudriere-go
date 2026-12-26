package engine

import (
	"bytes"
	"container/heap"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Keep mutually exclusive work in a separate heap. A running exclusive
// job must not prevent regular work from occupying other builders.
type readyQueue struct {
	lanes     [2]jobHeap
	count     int
	exclusive string
	priority  map[string]int
	seq       int
}
type readyJob struct {
	name          string
	priority, seq int
}
type jobHeap []readyJob

func (q jobHeap) Len() int { return len(q) }
func (q jobHeap) Less(i, j int) bool {
	if q[i].priority == q[j].priority {
		return q[i].seq < q[j].seq
	}
	return q[i].priority > q[j].priority
}
func (q jobHeap) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *jobHeap) Push(v any)   { *q = append(*q, v.(readyJob)) }
func (q *jobHeap) Pop() any {
	last := len(*q) - 1
	v := (*q)[last]
	(*q)[last] = readyJob{}
	*q = (*q)[:last]
	return v
}

func packageMatch(patterns []string, pkg string) bool {
	base := pkg
	if i := strings.LastIndexByte(base, '-'); i >= 0 {
		base = base[:i]
	}
	for _, pattern := range patterns {
		if ok, _ := filepath.Match(pattern, base); ok {
			return true
		}
	}
	return false
}

func (q *readyQueue) push(pkg string, run Run) {
	lane := 0
	if packageMatch(run.Exclusive, pkg) {
		lane = 1
	}
	priority := q.priority[pkg]
	if q.priority == nil && packageMatch(run.Boost, pkg) {
		priority = 99
	}
	q.seq++
	heap.Push(&q.lanes[lane], readyJob{pkg, priority, q.seq})
	q.count++
}

func (q *readyQueue) pop() string {
	lane := 0
	if q.exclusive == "" && len(q.lanes[1]) > 0 && (len(q.lanes[0]) == 0 || q.lanes[1][0].priority >= q.lanes[0][0].priority) {
		lane = 1
	}
	if len(q.lanes[lane]) == 0 {
		return ""
	}
	pkg := heap.Pop(&q.lanes[lane]).(readyJob).name
	if lane == 1 {
		q.exclusive = pkg
	}
	q.count--
	return pkg
}

func (q *readyQueue) release(pkg string) {
	if pkg == q.exclusive {
		q.exclusive = ""
	}
}

type timestampLog struct {
	mu      sync.Mutex
	dst     io.Writer
	start   time.Time
	partial bool
}

func (l *timestampLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := 0
	for len(data) > 0 {
		if !l.partial {
			sec := int(time.Since(l.start).Seconds())
			if _, e := fmt.Fprintf(l.dst, "[%02d:%02d:%02d] ", sec/3600, sec/60%60, sec%60); e != nil {
				return total, e
			}
		}
		size := len(data)
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			size = newline + 1
		}
		n, e := l.dst.Write(data[:size])
		total += n
		if e != nil {
			return total, e
		}
		if n != size {
			return total, io.ErrShortWrite
		}
		l.partial = data[n-1] != '\n'
		data = data[n:]
	}
	return total, nil
}
