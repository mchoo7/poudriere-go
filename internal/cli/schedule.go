package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/ucl"
)

type schedule struct {
	when, format string
	cmd          job
}

func readSchedule(entry json.RawMessage) (schedule, error) {
	var s schedule
	fields, err := daemonFields(entry)
	if err != nil {
		return s, err
	}
	for _, f := range fields {
		switch strings.ToLower(f.key) {
		case "when":
			s.when = settingText(f.raw)
		case "format":
			s.format = settingText(f.raw)
		case "cmd":
			cmd, err := trustedJob(f.raw)
			if err != nil {
				return s, err
			}
			s.cmd = cmd
		default:
			return s, fmt.Errorf("invalid schedule key %q", f.key)
		}
	}
	if s.when == "" || s.format == "" || s.cmd.Command == "" {
		return s, errors.New("invalid schedule entry")
	}
	_, err = scheduleTime(s.format, time.Time{})
	return s, err
}

// Both configuration and the daemon's -q restart argument are trusted.
// Socket requests have independent validation and may never set log paths.
func trustedJob(v json.RawMessage) (job, error) {
	var j job
	fields, err := daemonFields(v)
	if err != nil {
		return j, err
	}
	for _, f := range fields {
		if f.raw[0] == '[' || f.raw[0] == '{' || f.raw[0] == 'n' {
			return j, errors.New("expected job field")
		}
		switch strings.ToLower(f.key) {
		case "command":
			j.Command = settingText(f.raw)
		case "arguments":
			j.Arguments = settingText(f.raw)
		case "log":
			j.Log = settingText(f.raw)
		case "keep":
		default:
			return j, fmt.Errorf("invalid scheduled command key %q", f.key)
		}
	}
	if !validName(j.Command) || strings.HasPrefix(j.Command, "-") || j.Log != "" && !filepath.IsAbs(j.Log) {
		return j, errors.New("invalid job")
	}
	return j, nil
}

func readPending(s string) ([]job, error) {
	data, err := ucl.QueueData([]byte(s))
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if json.Unmarshal(data, &entries) != nil || entries == nil {
		return nil, errors.New("expected pending job array")
	}
	jobs := make([]job, 0, len(entries))
	for _, entry := range entries {
		j, e := trustedJob(entry)
		if e != nil {
			return nil, e
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// The reference calls strftime on gmtime once per second.
func scheduleTime(format string, t time.Time) (string, error) {
	return formatTime(format, t, false)
}
func formatTime(format string, t time.Time, buildName bool) (string, error) {
	var out strings.Builder
	for {
		prefix, rest, ok := strings.Cut(format, "%")
		out.WriteString(prefix)
		if !ok {
			return out.String(), nil
		}
		if rest == "" {
			return out.String() + "%", nil
		}
		// date(1) expands nanoseconds before invoking strftime(3).
		if buildName {
			n, width := 9, 0
			if rest[0] >= '1' && rest[0] <= '9' {
				n, width = int(rest[0]-'0'), 1
			}
			if len(rest) > width && rest[width] == 'N' {
				out.WriteString(fmt.Sprintf("%09d", t.Nanosecond())[:n])
				format = rest[width+1:]
				continue
			}
		}
		raw := rest
		var pad byte
		if strings.ContainsRune("-_0", rune(rest[0])) {
			pad, rest = rest[0], rest[1:]
		}
		if len(rest) > 0 && (rest[0] == 'E' || rest[0] == 'O') {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return out.String() + raw[len(raw)-1:], nil
		}
		c := rest[0]
		format = rest[1:]
		field, err := timeField(c, t)
		if err != nil {
			return "", err
		}
		if pad != 0 && strings.ContainsRune("CdeGgHIjklmMSUVWyY", rune(c)) {
			stripped := strings.TrimLeft(field, "0 ")
			if stripped == "" {
				stripped = "0"
			}
			fill := len(field) - len(stripped)
			if pad == '0' {
				stripped = strings.Repeat("0", fill) + stripped
			}
			if pad == '_' {
				stripped = strings.Repeat(" ", fill) + stripped
			}
			field = stripped
		}
		out.WriteString(field)
	}
}

var clockLayouts = map[byte]string{
	'Y': "2006", 'y': "06", 'm': "01", 'B': "January", 'b': "Jan", 'h': "Jan",
	'd': "02", 'e': "_2", 'a': "Mon", 'A': "Monday", 'j': "002", 'H': "15",
	'I': "03", 'M': "04", 'S': "05", 'T': "15:04:05", 'R': "15:04", 'F': "2006-01-02",
	'D': "01/02/06", 'p': "PM", 'r': "03:04:05 PM", 'z': "-0700", 'Z': "MST",
	'x': "01/02/06", 'X': "15:04:05", 'c': time.ANSIC, '+': time.UnixDate, 'v': "_2-Jan-2006",
}

func timeField(c byte, t time.Time) (string, error) {
	switch c {
	case '%':
		return "%", nil
	case 'n':
		return "\n", nil
	case 't':
		return "\t", nil
	case 'C':
		return fmt.Sprintf("%02d", t.Year()/100), nil
	case 'k':
		return fmt.Sprintf("%2d", t.Hour()), nil
	case 'l':
		return fmt.Sprintf("%2d", (t.Hour()+11)%12+1), nil
	case 'w':
		return strconv.Itoa(int(t.Weekday())), nil
	case 'u':
		return strconv.Itoa((int(t.Weekday())+6)%7 + 1), nil
	case 's':
		return strconv.FormatInt(t.Unix(), 10), nil
	case 'V', 'G', 'g':
		y, w := t.ISOWeek()
		if c == 'V' {
			return fmt.Sprintf("%02d", w), nil
		}
		if c == 'G' {
			return fmt.Sprintf("%04d", y), nil
		}
		return fmt.Sprintf("%02d", y%100), nil
	case 'U', 'W':
		wd := int(t.Weekday())
		if c == 'W' {
			wd = (wd + 6) % 7
		}
		return fmt.Sprintf("%02d", (t.YearDay()+6-wd)/7), nil
	}
	if layout, ok := clockLayouts[c]; ok {
		return t.Format(layout), nil
	}
	return string([]byte{c}), nil
}

func (s socketSettings) due(now time.Time, pending []job) []job {
	for _, entry := range s.schedules {
		if date, err := scheduleTime(entry.format, now.UTC()); err == nil && date == entry.when {
			pending = append(pending, entry.cmd)
		}
	}
	return pending
}

// Check for an installed upgrade only between commands. The listener and
// pid lock are close-on-exec. Re-open both with the original startup options.
func restartDaemon(path string, original os.FileInfo, args []string, pending []job) error {
	st, err := os.Stat(path)
	if err != nil || original == nil || os.SameFile(original, st) {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Geteuid() || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe daemon replacement")
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	argv := append([]string{"poudriered"}, args...)
	return syscall.Exec(path, append(argv, "-q", string(data)), os.Environ())
}
