package main

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"mmwatchdog/internal/checksandalerts"
)

const (
	// maxNameColumnWidth caps the padded width of check and node name columns
	// so one unusually long name never pushes every other row past column 80.
	maxNameColumnWidth = 44
	maxNodeColumnWidth = 32
)

// termStyle applies ANSI colors only when writing to a color-capable terminal.
// Its zero value produces plain text with no escape sequences.
type termStyle struct {
	color bool
}

// useColor reports whether CLI output should use ANSI styles.
func useColor(terminal bool, noColor, term string) bool {
	return terminal && noColor == "" && term != "dumb"
}

func stdoutStyle() termStyle {
	_, terminal := terminalSize(os.Stdout)
	return termStyle{color: useColor(terminal, os.Getenv("NO_COLOR"), os.Getenv("TERM"))}
}

func (s termStyle) wrap(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s termStyle) bold(text string) string   { return s.wrap("1", text) }
func (s termStyle) dim(text string) string    { return s.wrap("2", text) }
func (s termStyle) red(text string) string    { return s.wrap("31", text) }
func (s termStyle) green(text string) string  { return s.wrap("32", text) }
func (s termStyle) yellow(text string) string { return s.wrap("33", text) }

// pad styles text and pads it on the right to width runes so ANSI codes never
// break column alignment.
func (s termStyle) pad(text string, width int, styleFn func(string) string) string {
	styled := text
	if styleFn != nil {
		styled = styleFn(text)
	}
	if extra := width - utf8.RuneCountInString(text); extra > 0 {
		return styled + strings.Repeat(" ", extra)
	}
	return styled
}

func (s termStyle) stateStyle(state string) func(string) string {
	switch {
	case state == "ok" || state == "reporting" || state == "active":
		return s.green
	case state == "failed" || state == "silent":
		return s.red
	case state == "unknown" || state == "stale" || strings.HasPrefix(state, "confirming_") || strings.HasPrefix(state, "waiting_"):
		return s.yellow
	default:
		return nil
	}
}

func (s termStyle) state(state string) string {
	if fn := s.stateStyle(state); fn != nil {
		return fn(state)
	}
	return state
}

func (s termStyle) paddedState(state string, width int) string {
	return s.pad(state, width, s.stateStyle(state))
}

func (s termStyle) severityStyle(severity string) func(string) string {
	switch severity {
	case "sos":
		return s.red
	case "warn":
		return s.yellow
	default:
		return nil
	}
}

func (s termStyle) paddedSeverity(severity string, width int) string {
	return s.pad(severity, width, s.severityStyle(severity))
}

func (s termStyle) eventTypeStyle(evType string) func(string) string {
	switch evType {
	case "failed", "cannot_check", "delivery_gap", "history_gap", "raised_to_sos":
		return s.red
	case "recovered", "check_working", "node_joined":
		return s.green
	case "reminder", "maintenance_on", "maintenance_off", "rebooted", "closed_without_recovery",
		"recovery_command_started", "recovery_command_result",
		"systemd_unit_restart_requested", "systemd_unit_restart_result", "systemd_unit_restart_withheld",
		"recovery_attempts_reset", "set_aside":
		return s.yellow
	default:
		return nil
	}
}

func (s termStyle) paddedEventType(evType string, width int) string {
	return s.pad(evType, width, s.eventTypeStyle(evType))
}

// padColumn pads text on the right to width runes without truncating longer values.
func padColumn(text string, width int) string {
	if extra := width - utf8.RuneCountInString(text); extra > 0 {
		return text + strings.Repeat(" ", extra)
	}
	return text
}

// cappedColumnWidth returns the rune width of the longest item up to capWidth
// (or unlimited when capWidth <= 0).
func cappedColumnWidth(items []string, capWidth int) int {
	width := 0
	for _, item := range items {
		w := utf8.RuneCountInString(item)
		if (capWidth <= 0 || w <= capWidth) && w > width {
			width = w
		}
	}
	return width
}

// statePriority puts problems before healthy checks: failed first, then
// unknown, then transitional states (confirming_*, waiting_*), then ok.
func statePriority(state string) int {
	switch state {
	case "failed":
		return 0
	case "unknown":
		return 1
	case "ok":
		return 3
	default:
		return 2
	}
}

func sortCheckKeys(keys []string, stateOf func(string) string) {
	sort.Slice(keys, func(i, j int) bool {
		pi, pj := statePriority(stateOf(keys[i])), statePriority(stateOf(keys[j]))
		if pi != pj {
			return pi < pj
		}
		return keys[i] < keys[j]
	})
}

func exitCodeLabel(code int) string {
	switch code {
	case 0:
		return "ok"
	case 1:
		return "failed"
	case 3:
		return "unknown"
	default:
		return fmt.Sprintf("exit %d", code)
	}
}

func shortRevision(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

// cleanText replaces every control character so untrusted text cannot inject
// terminal escape sequences or break single-line layout.
func cleanText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, text)
}

// cleanMultiline preserves newlines and tabs for multi-line command output
// blocks while replacing all other control characters (including ESC and CR).
func cleanMultiline(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, text)
}

var observationType = reflect.TypeOf(checksandalerts.Observation{})

// cleaned returns a copy of v with the control characters in every string
// replaced, so text a node sent cannot write terminal escapes. Multi-line
// command stdout/stderr inside an Observation keeps newlines and tabs for
// readable indented rendering. JSON output relies on JSON escaping instead.
func cleaned[T any](v T) T {
	return clean(reflect.ValueOf(v)).Interface().(T)
}

func clean(v reflect.Value) reflect.Value {
	// Only strings and containers need cleaning; all other values are returned unchanged.
	//exhaustive:ignore
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(cleanText(v.String())).Convert(v.Type())
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		p := reflect.New(v.Type().Elem())
		p.Elem().Set(clean(v.Elem()))
		return p
	case reflect.Struct:
		c := reflect.New(v.Type()).Elem()
		c.Set(v)
		isObs := v.Type() == observationType
		for i := 0; i < c.NumField(); i++ {
			if !c.Field(i).CanSet() {
				continue
			}
			if isObs {
				name := v.Type().Field(i).Name
				if name == "Stdout" || name == "Stderr" {
					c.Field(i).SetString(cleanMultiline(v.Field(i).String()))
					continue
				}
			}
			c.Field(i).Set(clean(v.Field(i)))
		}
		return c
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			c.Index(i).Set(clean(v.Index(i)))
		}
		return c
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		c := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			c.SetMapIndex(clean(it.Key()), clean(it.Value()))
		}
		return c
	}
	return v
}
