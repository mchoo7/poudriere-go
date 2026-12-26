package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/user"
	"strconv"
	"strings"

	"poudriere/internal/ucl"
)

type accessRule struct {
	kind, name, argument string
	group                bool
	id                   string
}
type socketSettings struct {
	foreground        bool
	socket, pid, logs string
	rules             []accessRule
	declared          map[accessRule]bool
	schedules         []schedule
}

// Only the local configuration loader may expand includes. A parse error
// invalidates the entire replacement policy, including wildcard grants.
func readDaemon(path string) (socketSettings, error) {
	s := socketSettings{declared: map[accessRule]bool{}}
	data, err := ucl.DaemonConfig(path)
	if err != nil {
		return s, err
	}
	doc, err := daemonFields(data)
	if err != nil {
		return s, err
	}
	for _, field := range doc {
		key := strings.ToLower(field.key)
		switch key {
		case "socket", "pidfile", "logs", "cachedir", "foreground":
			value := settingText(field.raw)
			if value == "" {
				return s, fmt.Errorf("missing value for %s", key)
			}
			switch key {
			case "socket":
				s.socket = value
			case "pidfile":
				s.pid = value
			case "logs":
				s.logs = value
			case "foreground":
				switch strings.ToLower(value) {
				case "yes", "true", "on", "1":
					s.foreground = true
				case "no", "false", "off", "0":
				default:
					return s, errors.New("invalid foreground setting")
				}
			}
		case "schedule":
			var entries []json.RawMessage
			if json.Unmarshal(field.raw, &entries) != nil || entries == nil {
				return s, errors.New("expected schedule array")
			}
			for _, entry := range entries {
				sched, err := readSchedule(entry)
				if err != nil {
					return s, err
				}
				s.schedules = append(s.schedules, sched)
			}
		case "command", "operation":
			if err = s.permissions(accessRule{kind: key}, field.raw); err != nil {
				return s, err
			}
		default:
			return s, fmt.Errorf("unsupported poudriered setting %s", key)
		}
	}
	return s, nil
}

func (s *socketSettings) permissions(parent accessRule, block json.RawMessage) error {
	fields, err := daemonFields(block)
	if err != nil {
		return errors.New("expected named rules")
	}
	for _, field := range fields {
		grants, err := daemonFields(field.raw)
		if err != nil {
			return errors.New("expected permissions block")
		}
		rule := parent
		if rule.name == "" {
			rule.name = strings.ToLower(field.key)
		} else {
			rule.argument = field.key
		}
		s.declared[rule] = true
		for _, grant := range grants {
			key := strings.ToLower(grant.key)
			switch key {
			case "argument":
				if rule.kind != "command" || rule.argument != "" {
					return errors.New("invalid nested rule")
				}
				if err := s.permissions(rule, grant.raw); err != nil {
					return err
				}
			case "user", "group":
				values := []json.RawMessage{grant.raw}
				if grant.raw[0] == '[' {
					if err := json.Unmarshal(grant.raw, &values); err != nil {
						return err
					}
				}
				for _, v := range values {
					account := settingText(v)
					if account == "" || strings.ContainsAny(account, " \r\t\n") {
						return fmt.Errorf("invalid %s rule", key)
					}
					r := rule
					r.group = key == "group"
					if id, ok := accountID(account, r.group); ok {
						r.id = id
						s.rules = append(s.rules, r)
					}
				}
			default:
				return fmt.Errorf("unknown permission %q", key)
			}
		}
	}
	return nil
}

func (s socketSettings) allowed(conn *net.UnixConn, kind, name, args string) bool {
	raw, e := conn.SyscallConn()
	if e != nil {
		return false
	}
	var uid uint32
	var groups []uint32
	var err error
	if e = raw.Control(func(fd uintptr) { uid, groups, err = peerID(fd) }); e != nil || err != nil {
		return false
	}
	return s.permits(uid, groups, kind, name, args)
}

func accountID(value string, group bool) (string, bool) {
	if value == "*" {
		return value, true
	}
	if n, e := strconv.ParseUint(value, 10, 32); e == nil {
		return strconv.FormatUint(n, 10), true
	}
	if group {
		if g, e := user.LookupGroup(value); e == nil {
			return g.Gid, true
		}
	} else if u, e := user.Lookup(value); e == nil {
		return u.Uid, true
	}
	return "", false
}

func (s socketSettings) permits(uid uint32, groups []uint32, kind, name, args string) bool {
	// An explicit command or flag shadows its wildcard, including when no
	// named accounts on this host matched the explicit block.
	rule := accessRule{kind: kind, name: name}
	if !s.declared[rule] {
		rule.name = "*"
	}
	match := func(argument string) bool {
		for _, r := range s.rules {
			if r.kind != kind || r.name != rule.name || r.argument != argument {
				continue
			}
			if r.id == "*" || !r.group && r.id == strconv.FormatUint(uint64(uid), 10) {
				return true
			}
			if r.group {
				for _, g := range groups {
					if r.id == strconv.FormatUint(uint64(g), 10) {
						return true
					}
				}
			}
		}
		return false
	}
	if match("") {
		return true
	}
	if kind != "command" {
		return false
	}
	sawFlag := false
	for _, arg := range strings.Fields(args) {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		sawFlag = true
		rule.argument = arg
		if !s.declared[rule] {
			arg = "*"
		}
		if !match(arg) {
			return false
		}
	}
	return sawFlag
}
