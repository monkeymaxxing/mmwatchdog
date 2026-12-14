package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/config"
	"mmwatchdog/internal/daemon"
	"mmwatchdog/internal/fleet"
	"mmwatchdog/internal/incidents"
	"mmwatchdog/internal/store"
)

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

func TestUseColorDetection(t *testing.T) {
	for _, tc := range []struct {
		terminal bool
		noColor  string
		term     string
		want     bool
	}{
		{true, "", "xterm-256color", true},
		{true, "", "", true},
		{false, "", "xterm-256color", false},
		{true, "1", "xterm-256color", false},
		{true, "", "dumb", false},
	} {
		if got := useColor(tc.terminal, tc.noColor, tc.term); got != tc.want {
			t.Errorf("useColor(%v, %q, %q) = %v, want %v", tc.terminal, tc.noColor, tc.term, got, tc.want)
		}
	}
}

func TestPrintObservationFormattingAndSanitization(t *testing.T) {
	codeZero, codeFail := 0, 2
	at := time.Date(2026, 10, 7, 15, 0, 0, 876543210, time.UTC)
	obs := checksandalerts.Observation{
		Status:   "failed",
		Message:  "script failed",
		At:       at,
		ExitCode: &codeFail,
		Stdout:   "first line\r\n\x1b[31minjected\x1b[0m line\n\tindented\n",
		Stderr:   "single line error\n",
		Measurements: map[string]checksandalerts.Measurement{
			"latency": {Value: 0.014066676000000001, Unit: "seconds"},
			"ratio":   {Value: 1.3136446},
		},
	}
	out, err := capture(t, func() error { printObservation(obs, false); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("escape sequence leaked into output:\n%q", out)
	}
	for _, want := range []string{
		"  Observed: 2026-10-07T15:00:01Z\n",
		"  Exit code: 2\n",
		"  stdout:\n    first line\n    \ufffd[31minjected\ufffd[0m line\n    \tindented\n",
		"  stderr: single line error\n",
		"  latency: 0.01407 seconds\n",
		"  ratio: 1.314\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"876543210", `stdout: "`, `\n`, "0.014066676"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("unexpected %q in:\n%s", unwanted, out)
		}
	}

	// In check-now, ok checks omit Observed and Exit code: 0, while expanded checks are separated by blank lines.
	observations := map[string]checksandalerts.Observation{
		"alpha": {Status: "ok", Message: "200 OK", At: at, ExitCode: &codeZero},
		"beta":  {Status: "ok", Message: "fast", At: at, ExitCode: &codeZero, Measurements: map[string]checksandalerts.Measurement{"ms": {Value: 12.3456, Unit: "ms"}}},
		"gamma": obs,
	}
	checkNowOut, err := capture(t, func() error { printCheckNow("app", observations, false, termStyle{}); return nil })
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "Check group app\n\nalpha  ok      200 OK\n\nbeta   ok      fast\n  ms: 12.35 ms\n\ngamma  failed  script failed\n  Observed: 2026-10-07T15:00:01Z\n  Exit code: 2\n"
	if !strings.HasPrefix(checkNowOut, wantPrefix) {
		t.Fatalf("got:\n%s\nwant prefix:\n%s", checkNowOut, wantPrefix)
	}
	if strings.Contains(checkNowOut, "Exit code: 0") || strings.Count(checkNowOut, "Observed:") != 1 {
		t.Fatalf("noisy ok fields not omitted:\n%s", checkNowOut)
	}
}

func TestStatusSortingDynamicColumnsAndTTYColor(t *testing.T) {
	huge := "very_long_group_name/a_check_name_that_exceeds_the_column_cap_by_far"
	statusPayload, _ := json.Marshal(map[string]any{
		"summary": map[string]any{"exit_code": 1, "attention": []any{}},
		"checks": map[string]incidents.CheckStatus{
			"z_ok/http":       {CheckState: incidents.CheckState{CheckGroup: "z_ok", Check: "http", Last: checksandalerts.Observation{Status: "ok", Message: "200 OK"}}, State: "ok"},
			"a_ok/disk":       {CheckState: incidents.CheckState{CheckGroup: "a_ok", Check: "disk", Last: checksandalerts.Observation{Status: "ok", Message: "42%"}}, State: "ok"},
			huge:              {CheckState: incidents.CheckState{CheckGroup: "very_long_group_name", Check: "a_check_name_that_exceeds_the_column_cap_by_far", Last: checksandalerts.Observation{Status: "ok", Message: "fine"}}, State: "ok"},
			"m_wait/hb":       {CheckState: incidents.CheckState{CheckGroup: "m_wait", Check: "hb", Last: checksandalerts.Observation{Status: "ok", Message: "waiting"}}, State: "waiting_for_first_heartbeat"},
			"b_fail/postgres": {CheckState: incidents.CheckState{CheckGroup: "b_fail", Check: "postgres", Last: checksandalerts.Observation{Status: "failed", Message: "refused \x1b[2J"}}, State: "failed"},
		},
		"fleet_hub_role_address": "hub:8445",
	})

	plain, err := capture(t, func() error { return printStatusStyled(statusPayload, "", false, termStyle{}) })
	if err == nil {
		t.Fatal("expected exitStatus(1)")
	}
	// Problems appear before ok checks with a blank line between them and before the footer.
	failPos := strings.Index(plain, "b_fail/postgres")
	waitPos := strings.Index(plain, "m_wait/hb")
	okPos := strings.Index(plain, "\n\na_ok/disk")
	footerPos := strings.Index(plain, "\n\nAlert deliveries:")
	if !(failPos > 0 && waitPos > failPos && okPos > waitPos && footerPos > okPos) {
		t.Fatalf("unexpected section order:\n%s", plain)
	}
	// Huge check name must not push short check rows out to col 70+; state column must fit waiting_for_first_heartbeat cleanly.
	if !strings.Contains(plain, "a_ok/disk        ok                           42%\n") {
		t.Fatalf("expected tight dynamic columns unaffected by huge name:\n%s", plain)
	}
	if !strings.Contains(plain, huge+"  ok                           fine\n") {
		t.Fatalf("expected huge name preserved without truncation:\n%s", plain)
	}
	if strings.Contains(plain, "\x1b") || !strings.Contains(plain, "refused \ufffd[2J") {
		t.Fatalf("expected sanitized output without escapes:\n%s", plain)
	}

	// TTY color adds green/red/yellow without changing alignment or text.
	colored, _ := capture(t, func() error { return printStatusStyled(statusPayload, "", false, termStyle{color: true}) })
	for _, want := range []string{"\x1b[31mfailed\x1b[0m", "\x1b[33mwaiting_for_first_heartbeat\x1b[0m", "\x1b[32mok\x1b[0m"} {
		if !strings.Contains(colored, want) {
			t.Errorf("missing ANSI color %q in:\n%s", want, colored)
		}
	}
	if stripANSI(colored) != plain {
		t.Fatalf("TTY styling altered plain text:\ncolored(stripped):\n%s\nplain:\n%s", stripANSI(colored), plain)
	}
}

func TestFleetNodeSectionsEventCapAndShortSHA(t *testing.T) {
	now := time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC)
	events := make([]checksandalerts.Event, 25)
	for i := range events {
		events[i] = checksandalerts.Event{
			At:         now.Add(-time.Duration(i) * time.Minute),
			Type:       "recovery_command_started",
			CheckGroup: "app",
			Check:      "worker",
			Message:    fmt.Sprintf("attempt %d", i+1),
		}
	}
	node := fleet.FleetNode{
		Name:       "app-1",
		State:      "reporting",
		ExitCode:   1,
		Joined:     now.Add(-24 * time.Hour),
		LastReport: now,
		NodeStatusReport: &fleet.NodeStatusReport{
			Build: fleet.Build{Version: "0.2.0", Revision: "0123456789abcdef0123456789abcdef01234567", OS: "linux", Arch: "amd64"},
			Checks: map[string]fleet.ReportedCheck{
				"z_healthy/mem": {State: "ok", Message: "40%"},
				"a_bad/api": {
					State:   "failed",
					Message: "502",
					FailureIncident: &incidents.Track{
						Incident: "inc-1",
						Evidence: &checksandalerts.Evidence{
							Incident: "inc-1",
							Observation: checksandalerts.Observation{
								Status: "failed",
								Stdout: "line one\nline two\n",
							},
						},
					},
				},
			},
		},
		Events: events,
	}
	encoded, _ := json.Marshal(node)

	// Default caps events to 15 and shows a clear note.
	capped, _ := capture(t, func() error { return printNodeStyled(encoded, false, false, now, termStyle{}) })
	for _, want := range []string{
		"app-1: reporting, failed\n\nOverview\n",
		"Build: mmwatchdog 0.2.0 (0123456789ab, linux/amd64);",
		"\n\nChecks\na_bad/api      failed  502\n",
		"  stdout:\n    line one\n    line two\n",
		"\n\nz_healthy/mem  ok      40%\n",
		"\n\nRecent events\n",
		"recovery_command_started  app/worker — attempt 1\n",
		"Showing 15 of 25 events; use --last or --since to see more.\n",
	} {
		if !strings.Contains(capped, want) {
			t.Errorf("missing %q in:\n%s", want, capped)
		}
	}
	if strings.Contains(capped, "0123456789abcdef0123456789") || strings.Contains(capped, "attempt 16") {
		t.Fatalf("expected truncated SHA and capped events:\n%s", capped)
	}

	// Explicit time range (--last / --since) shows all events without capping.
	full, _ := capture(t, func() error { return printNodeStyled(encoded, false, true, now, termStyle{}) })
	if !strings.Contains(full, "attempt 25") || strings.Contains(full, "Showing 15 of 25") {
		t.Fatalf("expected all 25 events when allEvents=true:\n%s", full)
	}
}

func TestEventsAlignmentSeparatorAndDuplicateIncidentOmission(t *testing.T) {
	at := time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC)
	events := []checksandalerts.Event{
		{
			At:         at,
			Type:       "failed",
			CheckGroup: "app",
			Check:      "http",
			Incident:   "inc-1",
			Message:    "500 internal error",
			Evidence: &checksandalerts.Evidence{
				Incident:    "inc-1",
				Observation: checksandalerts.Observation{Status: "failed", Message: "500 internal error"},
			},
		},
		{
			At:         at.Add(time.Minute),
			Type:       "recovery_command_started",
			CheckGroup: "app",
			Check:      "http",
			Incident:   "inc-1",
			Message:    "run recovery command, attempt 1",
		},
		{
			At:      at.Add(2 * time.Minute),
			Type:    "rebooted",
			Message: "node rebooted",
		},
	}
	plain, err := capture(t, func() error { printEvents(events, true, termStyle{}); return nil })
	if err != nil {
		t.Fatal(err)
	}
	// First event has Confirmed incident: inc-1, so duplicate Incident: inc-1 is omitted.
	// Second event has no Evidence, so Incident: inc-1 is kept.
	if strings.Count(plain, "  Incident: inc-1\n") != 1 || strings.Count(plain, "  Confirmed incident: inc-1\n") != 1 {
		t.Fatalf("unexpected incident lines:\n%s", plain)
	}
	for _, want := range []string{
		"2026-10-07T15:00:00Z  failed                    app/http — 500 internal error\n",
		"\n\n2026-10-07T15:01:00Z  recovery_command_started  app/http — run recovery command, attempt 1\n  Incident: inc-1\n",
		"\n\n2026-10-07T15:02:00Z  rebooted                  node rebooted\n",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}
	colored, _ := capture(t, func() error { printEvents(events, true, termStyle{color: true}); return nil })
	if !strings.Contains(colored, "\x1b[31mfailed\x1b[0m") || !strings.Contains(colored, "\x1b[33mrecovery_command_started\x1b[0m") {
		t.Fatalf("expected colored event types:\n%s", colored)
	}
	if stripANSI(colored) != plain {
		t.Fatalf("TTY styling changed event text:\n%s\nvs\n%s", stripANSI(colored), plain)
	}
}

func TestReadingsListCompressionAndRedBreachHighlight(t *testing.T) {
	now := time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC)
	limit := 90.0
	runs := []store.RunReadings{}
	for i := 0; i < 25; i++ {
		val := 40.0 + float64(i%5)
		if i == 12 || i == 13 {
			val = 95.0
		}
		runs = append(runs, store.RunReadings{
			At:         now.Add(time.Duration(i) * time.Minute),
			CheckGroup: "machine",
			Check:      "memory",
			Measurements: map[string]store.MeasurementReading{
				"memory_used_percent": {Value: val, Unit: "percent", FailWhenMeasurementAbove: &limit},
			},
		})
	}
	result := readingsResult{Since: now, Until: now.Add(24 * time.Minute), CheckGroup: "machine", Nodes: []nodeReadings{summarizeReadings("", runs)}}

	plain, err := capture(t, func() error { printReadingsList(result, nil, false, false); return nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"15:00:00 to 15:11:00   12 readings within the limits (40 to 44)\n",
		"15:12:00   95   above the limit\n",
		"15:13:00   95   above the limit\n",
		"15:14:00 to 15:24:00   11 readings within the limits (40 to 44)\n",
		"(use --all to list every reading)\n",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}

	colored, _ := capture(t, func() error { printReadingsList(result, nil, true, false); return nil })
	if !strings.Contains(colored, "\x1b[31mabove the limit\x1b[0m") {
		t.Fatalf("expected red breach highlight:\n%s", colored)
	}
	if stripANSI(colored) != plain {
		t.Fatalf("styling changed readings list text:\n%s\nvs\n%s", stripANSI(colored), plain)
	}
}

func TestWrapPlacesAndValidateTTYWarnings(t *testing.T) {
	places := []string{"check_groups/api.yml:10", "check_groups/web.yml:22", "check_groups/worker.yml:5", "check_groups/cron.yml:18"}
	wrapped := wrapPlaces(places, 10, "          ", 60)
	if !strings.Contains(wrapped, ",\n          check_groups/worker.yml:5") {
		t.Fatalf("expected wrapped call sites:\n%s", wrapped)
	}

	warnings := config.ValidationWarnings{
		ChecksWithoutAlertDestination: []config.CheckWithoutAlertDestination{{CheckGroup: "app", Check: "http", AlertSeverity: "warn"}},
	}
	colored := validationWarningsText("app01", warnings, termStyle{color: true})
	if !strings.Contains(colored, "\x1b[33mWarning:\x1b[0m app/http:") {
		t.Fatalf("expected yellow Warning heading:\n%s", colored)
	}
	reloaded := reloadResultText("app01", daemon.ReloadResult{
		DestinationVerifications: []daemon.DestinationVerificationResult{
			{Destination: "pager", DestinationVerification: checksandalerts.DestinationVerification{CanVerifyWithoutMessage: true, AcceptsAddressAndCredential: false, VerificationMessage: "bad token"}},
		},
	}, termStyle{color: true})
	if !strings.Contains(reloaded, "Destination pager: \x1b[31mfailed:\x1b[0m bad token") {
		t.Fatalf("expected red failed verification:\n%s", reloaded)
	}
}
