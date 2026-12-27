package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Only the worker owning this ID writes its phase between start and idle.
type phaseKey struct{}

func (j *journal) jobContext(ctx context.Context, id int, t Task, started int64) context.Context {
	field := fmt.Sprintf("status.%02d", id)
	origin, pkg := t.Display()
	return context.WithValue(ctx, phaseKey{}, func(phase string) error {
		now := buildClock()
		if err := j.session.Phase(t.Package, phase, j.offset(t.Package), now); err != nil {
			return err
		}
		return j.put(field, fmt.Sprintf("%s:%s:%s:%d:%d", phase, origin, pkg, started, now))
	})
}

// SetPhase publishes the active make phase without changing the job's start
// time. Workers can also run outside a journal, for example in a dry run.
func SetPhase(ctx context.Context, phase string) error {
	if report, ok := ctx.Value(phaseKey{}).(func(string) error); ok {
		if err := report(phase); err != nil {
			return errors.Join(ErrBuilder, err)
		}
	}
	return nil
}

// The load scale is based on configured parallelism, before restricting
// the worker count to the size of this queue.
func formatLoad(load string, parallel int) string {
	fields := strings.Fields(strings.Trim(load, " {}\t\n"))
	if len(fields) != 3 {
		return ""
	}
	one, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("(%2.0f%%) %s", one*100/float64(max(1, parallel)), strings.Join(fields, " "))
}

func formatSwap(devices string) string {
	var total, used uint64
	for line := range strings.Lines(devices) {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.HasPrefix(f[0], "/") {
			continue
		}
		n, e := strconv.ParseUint(f[1], 10, 64)
		u, e2 := strconv.ParseUint(f[2], 10, 64)
		if e == nil && e2 == nil {
			total += n
			used += u
		}
	}
	if total == 0 {
		return ""
	}
	return fmt.Sprintf("%.2f%%", float64(used)*100/float64(total))
}

func (j *journal) sample(parallel int) error {
	load, swap := systemStats(min(parallel, runtime.NumCPU()))
	elapsed, now := int64(time.Since(j.run.Started)/time.Second), buildClock()
	if err := j.session.Sample(load, swap, elapsed, now, memoryBytes()); err != nil {
		return err
	}
	if j.run.DisableJSON {
		return nil
	}
	if load != "" {
		if err := j.put("snap_loadavg", load); err != nil {
			return err
		}
		if err := j.put("snap_swapinfo", swap); err != nil {
			return err
		}
	}
	if err := j.put("snap_elapsed", strconv.FormatInt(elapsed, 10)); err != nil {
		return err
	}
	return j.put("snap_now", strconv.FormatInt(now, 10))
}

// Refresh legacy JSON independently of scheduling and of the live console.
// Join before final publication so a slow update cannot overwrite the result.
// Transient sampling errors are retried, final publication errors are returned.
func (j *journal) updates(path string, parallel int) func() {
	c := j.run
	c.Reporter.Write = nil // Static HTML is generated at start and finish.
	interval := c.JSONInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(interval):
				if j.sample(parallel) == nil && !c.DisableJSON {
					_ = c.reports(path, j.db)
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

// WorkerTime uses the same clock as the timestamps in builder status files.
func WorkerTime() int64 { return buildClock() }
