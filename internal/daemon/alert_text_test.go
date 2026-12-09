package daemon

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/config"
	"mmwatchdog/internal/fleet"
	"mmwatchdog/internal/incidents"
	"mmwatchdog/internal/store"
	"mmwatchdog/internal/testhelpers"
)

func TestAlertTextValidationAndIdentityExclusionOnReload(t *testing.T) {
	t.Parallel()
	// Rejected when authored on a group that has checks:.
	_, err := config.Load(testhelpers.ConfigFile(t, `check_groups:
  g:
    check_every: 10s
    time_limit_per_run: 5s
    alert_after_failing_for: 1m
    recovered_after_healthy_for: 1m
    alert_text:
      what_is_checked: "wrong place"
    checks:
      a:
        shell: 'true'
        alert_severity: warn
`))
	if err == nil || !strings.Contains(err.Error(), "set alert_text on each check under checks") {
		t.Fatalf("expected group-level alert_text rejection, got %v", err)
	}
	// Rejected when empty block or over-long title.
	_, err = config.Load(testhelpers.ConfigFile(t, `check_groups:
  g:
    check_every: 10s
    time_limit_per_run: 5s
    alert_after_failing_for: 1m
    recovered_after_healthy_for: 1m
    shell: 'true'
    alert_severity: warn
    alert_text: {}
`))
	if err == nil || !strings.Contains(err.Error(), "alert_text") {
		t.Fatalf("expected empty alert_text rejection, got %v", err)
	}
	_, err = config.Load(testhelpers.ConfigFile(t, `check_groups:
  g:
    check_every: 10s
    time_limit_per_run: 5s
    alert_after_failing_for: 1m
    recovered_after_healthy_for: 1m
    shell: 'true'
    alert_severity: warn
    alert_text:
      title_when_failing: "`+strings.Repeat("x", 95)+`"
`))
	if err == nil || !strings.Contains(err.Error(), "title_when_failing") {
		t.Fatalf("expected too-long title_when_failing rejection, got %v", err)
	}

	// Reloading alert_text wording keeps an open incident intact and updates
	// future alerts (such as recovery) to use the new wording.
	p, c := daemonConfig(t)
	c.Alerts.Destinations = map[string]checksandalerts.Destination{
		"ops": {AlertSeverities: testhelpers.AllSeverities, Inputs: &checksandalerts.Webhook{URL: "http://127.0.0.1:9/hook"}, TimeLimitPerDeliveryAttempt: "5s", RemindEvery: "1h"},
	}
	c.CheckGroups = map[string]checksandalerts.CheckGroup{
		"site": {
			Timing: checksandalerts.Timing{CheckEvery: "10s", TimeLimitPerRun: "5s", AlertAfterFailingFor: "0s", AlertAfterCannotCheckFor: "0s", RecoveredAfterHealthyFor: "0s"},
			Checks: map[string]checksandalerts.NamedCheck{
				"home": {Check: checksandalerts.Check{
					Inputs:                &checksandalerts.Shell{Script: "true"},
					AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "warn"},
					AlertText: &checksandalerts.AlertText{
						WhatIsChecked:    "the public homepage",
						TitleWhenFailing: "Public homepage is down",
						TitleWhenOKAgain: "Public homepage is back up",
						Explanation:      "Visitors cannot load the landing page.",
					},
				}},
			},
		},
	}
	writeConfig(t, p, c)
	d, err := NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	now := time.Now().UTC()
	d.mu.Lock()
	ev := d.snapshot.Checks["site/home"].Observe(checksandalerts.Observation{Status: "failed", At: now, Message: "HTTP 503"}, d.checks["site/home"].def.Timing, false)
	if err := d.record(ev); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	openID := d.snapshot.Checks["site/home"].FailureIncident.Incident
	// Verify what_is_checked is exported in ReportedCheck and StatusSummary.
	checks, _, _ := d.status("", now, nil)
	d.mu.Unlock()
	summary := incidents.Summarize(checks, "")

	if openID == "" {
		t.Fatal("expected open failure incident")
	}
	if len(summary.Attention) != 1 || summary.Attention[0].WhatIsChecked != "the public homepage" {
		t.Fatalf("expected WhatIsChecked in Attention, got %+v", summary.Attention)
	}
	reported := fleet.ReportedCheckOf(checks["site/home"])
	if reported.WhatIsChecked != "the public homepage" {
		t.Fatalf("expected WhatIsChecked in ReportedCheck, got %+v", reported)
	}

	// Update alert_text and reload — open incident must NOT retire!
	updated := c.CheckGroups["site"].Checks["home"]
	updated.AlertText = &checksandalerts.AlertText{
		WhatIsChecked:    "the main website",
		TitleWhenFailing: "Main website is down",
		TitleWhenOKAgain: "Main website is back online",
	}
	c.CheckGroups["site"].Checks["home"] = updated
	writeConfig(t, p, c)
	if _, err := d.reload(); err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	afterID := d.snapshot.Checks["site/home"].FailureIncident.Incident
	// Recover after reload and verify updated TitleWhenOKAgain is used.
	recEv := d.snapshot.Checks["site/home"].Observe(checksandalerts.Observation{Status: "ok", At: now.Add(time.Minute), Message: "HTTP 200"}, d.checks["site/home"].def.Timing, false)
	if err := d.record(recEv); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	d.mu.Unlock()

	if afterID != openID {
		t.Fatalf("reloading alert_text changed incident ID: before=%q after=%q", openID, afterID)
	}
	queued := queuedEvents(t, d)
	if len(queued) != 2 {
		t.Fatalf("expected 2 queued alerts (failed + recovered), got %d: %+v", len(queued), queued)
	}
	if !strings.HasSuffix(queued[0].Title, ": Public homepage is down") || !strings.Contains(queued[0].Body, "Visitors cannot load the landing page.") {
		t.Fatalf("unexpected opening alert: title=%q body=%q", queued[0].Title, queued[0].Body)
	}
	if !strings.HasSuffix(queued[1].Title, ": Main website is back online") || !strings.HasPrefix(queued[1].TitleWithAlertSeverity, "Resolved: ") {
		t.Fatalf("unexpected recovery alert after reload: title=%q withSev=%q", queued[1].Title, queued[1].TitleWithAlertSeverity)
	}
}

func TestCanCheckAgainBodyIncludesDurationAndCurrentResult(t *testing.T) {
	t.Parallel()
	st := incidents.CheckState{
		CheckGroup:            "desk",
		Check:                 "wrong_code",
		AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "info"},
		AlertText:             &checksandalerts.AlertText{WhatIsChecked: "phone-code logins on the systems desk"},
	}
	timing := checksandalerts.Timing{AlertAfterFailingFor: "0s", AlertAfterCannotCheckFor: "0s", RecoveredAfterHealthyFor: "0s"}
	t0 := time.Date(2026, 12, 2, 17, 25, 0, 0, time.UTC)
	open := st.Observe(checksandalerts.Observation{Status: "unknown", At: t0, Message: "timed out"}, timing, false)
	if len(open) != 1 || open[0].Type != "cannot_check" {
		t.Fatalf("expected cannot_check, got %+v", open)
	}
	open[0].Node = "desk01"
	open[0].WriteAlertTexts(open, "")
	if open[0].Title != "desk01: Monitoring could not check phone-code logins on the systems desk" {
		t.Fatalf("unexpected cannot_check title: %q", open[0].Title)
	}
	if !strings.Contains(open[0].Body, "This is a monitoring error, not a confirmed problem with the service itself.") || !strings.Contains(open[0].Body, "Reason: timed out") {
		t.Fatalf("unexpected cannot_check body: %q", open[0].Body)
	}

	rec := st.Observe(checksandalerts.Observation{Status: "ok", At: t0.Add(3 * time.Minute), Message: "no new log lines"}, timing, false)
	if len(rec) != 1 || rec[0].Type != "can_check_again" {
		t.Fatalf("expected can_check_again, got %+v", rec)
	}
	rec[0].Node = "desk01"
	rec[0].WriteAlertTexts(rec, "")
	if rec[0].TitleWithAlertSeverity != "Cleared: desk01: Monitoring is checking phone-code logins on the systems desk again" {
		t.Fatalf("unexpected can_check_again title: %q", rec[0].TitleWithAlertSeverity)
	}
	if !strings.Contains(rec[0].Body, "Monitoring could not check for 3m, and is checking again now.") ||
		!strings.Contains(rec[0].Body, "Current check result: ok (no new log lines). No action needed.") {
		t.Fatalf("unexpected can_check_again body: %q", rec[0].Body)
	}
}

func TestMultiDayReminderDateAndNoStaleEvidenceAndNoDuplicateExitCode(t *testing.T) {
	t.Parallel()
	code := 1
	t0 := time.Date(2026, 12, 1, 14, 2, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 2, 14, 2, 0, 0, time.UTC)
	st := incidents.CheckState{
		CheckGroup:            "app",
		Check:                 "shell",
		AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "warn"},
	}
	timing := checksandalerts.Timing{AlertAfterFailingFor: "0s", RecoveredAfterHealthyFor: "1m"}
	openObs := checksandalerts.Observation{Status: "failed", At: t0, Message: "command exited 1", ExitCode: &code, Stderr: "old error"}
	openEvents := st.Observe(openObs, timing, false)
	openEvents[0].Node = "web-1"
	openEvents[0].WriteAlertTexts(openEvents, "")
	// No duplicate "exit code: 1" when message already says "command exited 1".
	if strings.Contains(openEvents[0].Body, "exit code: 1") {
		t.Fatalf("expected no duplicate exit code line, got %q", openEvents[0].Body)
	}

	// Next run has a different failure message; reminder next day includes the
	// date and omits the stale opening stderr.
	st.Observe(checksandalerts.Observation{Status: "failed", At: t1.Add(-time.Minute), Message: "command exited 2"}, timing, false)
	dests := map[string]checksandalerts.Destination{
		"ops": {AlertSeverities: testhelpers.AllSeverities, RemindEvery: "1h"},
	}
	rems := st.Reminders(dests, t1)
	if len(rems) != 1 {
		t.Fatalf("expected 1 reminder, got %+v", rems)
	}
	rems[0].Node = "web-1"
	rems[0].WriteAlertTexts(rems, "")
	if !strings.Contains(rems[0].Message, "2026-12-01 14:02 UTC") {
		t.Fatalf("expected full date on multi-day reminder, got %q", rems[0].Message)
	}
	if strings.Contains(rems[0].Body, "old error") {
		t.Fatalf("expected stale opening stderr omitted on reminder with changed latest result, got %q", rems[0].Body)
	}
}

func TestEmailDestinationThreadsIncidentWithInReplyToAndReferences(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	captured := make(chan string, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				write := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
				write("220 test.local ESMTP")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					upper := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
						write("250 test.local")
					case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
						write("250 ok")
					case upper == "DATA":
						write("354 go ahead")
						var body strings.Builder
						for {
							l, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if l == ".\r\n" || l == ".\n" {
								break
							}
							body.WriteString(l)
						}
						captured <- body.String()
						write("250 queued")
					case upper == "QUIT":
						write("221 bye")
						return
					default:
						write("250 ok")
					}
				}
			}(conn)
		}
	}()

	dest := checksandalerts.Destination{
		TimeLimitPerDeliveryAttempt: "5s",
		Inputs: &checksandalerts.Email{
			SMTPServer:             ln.Addr().String(),
			SMTPConnectionSecurity: checksandalerts.SMTPUnencrypted,
			From:                   "watchdog@example.com",
			To:                     []string{"oncall@example.com"},
		},
	}
	sender := checksandalerts.EmailSender{Delivery: checksandalerts.DeliveryOf{Destination: dest}}
	fleetKey := checksandalerts.FleetIncidentKey("site/home failed")
	ev1 := checksandalerts.Event{ID: "ev1", Incident: "inc-abc", FleetIncidentKey: fleetKey, Type: "failed", AlertSeverity: "warn", TitleWithAlertSeverity: "Warning: web01: Website is down", Body: "HTTP 503", At: time.Now().UTC()}
	evGrouped := checksandalerts.Event{ID: "ev2", FleetIncidentKey: fleetKey, Type: "raised", AlertSeverity: "sos", TitleWithAlertSeverity: "SOS: Website is down on 2 nodes", Body: "HTTP 503", At: time.Now().UTC()}
	evRec := checksandalerts.Event{ID: "ev3", Incident: "inc-abc", FleetIncidentKey: fleetKey, Type: "recovered", AlertSeverity: "sos", TitleWithAlertSeverity: "Resolved SOS: web01: Website is back up", Body: "HTTP 200", At: time.Now().UTC()}
	evBad := checksandalerts.Event{ID: "ev4", Incident: "abc\r\nReply-To: evil@example.com", Type: "failed", AlertSeverity: "warn", TitleWithAlertSeverity: "Warning: web01: Bad id", Body: "test", At: time.Now().UTC()}
	for _, ev := range []checksandalerts.Event{ev1, evGrouped, evRec, evBad} {
		if err := sender.Send(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	m1, m2, m3, m4 := <-captured, <-captured, <-captured, <-captured
	wantHeader := "In-Reply-To: <incident-" + fleetKey + "@example.com>\r\nReferences: <incident-" + fleetKey + "@example.com>\r\n"
	if !strings.Contains(m1, wantHeader) || !strings.Contains(m2, wantHeader) || !strings.Contains(m3, wantHeader) {
		t.Fatalf("expected matching fleet-consistent threading headers:\nm1:\n%s\nm2:\n%s\nm3:\n%s", m1, m2, m3)
	}
	m4Headers, _, _ := strings.Cut(m4, "\r\n\r\n")
	if strings.Contains(m4Headers, "Reply-To:") || strings.Contains(m4Headers, "In-Reply-To:") {
		t.Fatalf("expected unsafe incident ID not to inject email headers:\n%s", m4Headers)
	}
}

func TestGroupedCanCheckAgainPreservesPerNodeResultsAndReminderOmitsStaleEvidence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC)
	at := &checksandalerts.AlertText{WhatIsChecked: "phone-code logins on the systems desk"}
	m1 := checksandalerts.Event{
		ID: incidents.ID(), Node: "desk01", CheckGroup: "desk", Check: "logins", Type: "can_check_again",
		AlertSeverity: "info", At: now, AlertText: at.Clone(),
		Message: "Monitoring could not check for 3m, and is checking again now. Current check result: ok (no new log lines). No action needed.",
	}
	m2 := checksandalerts.Event{
		ID: incidents.ID(), Node: "desk02", CheckGroup: "desk", Check: "logins", Type: "can_check_again",
		AlertSeverity: "info", At: now, AlertText: at.Clone(),
		Message: "Monitoring could not check for 5m, and is checking again now. Current check result: failed (2 new lines matched the check pattern).",
	}
	combined := store.Combine([]checksandalerts.Event{m1, m2}, "util01")
	combined.WriteAlertTexts([]checksandalerts.Event{m1, m2}, "util01")
	if !strings.Contains(combined.Body, "desk01: Monitoring could not check for 3m") ||
		!strings.Contains(combined.Body, "Current check result: ok (no new log lines). No action needed.") ||
		!strings.Contains(combined.Body, "desk02: Monitoring could not check for 5m") ||
		!strings.Contains(combined.Body, "Current check result: failed (2 new lines matched the check pattern).") {
		t.Fatalf("expected grouped can_check_again body to keep per-node outcomes, got:\n%s", combined.Body)
	}

	// Reminder omits opening stderr even when the latest failure message string
	// matches the opening failure message string ("command exited 1").
	code := 1
	st := incidents.CheckState{
		CheckGroup:            "app",
		Check:                 "shell",
		AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "warn"},
	}
	timing := checksandalerts.Timing{AlertAfterFailingFor: "0s", RecoveredAfterHealthyFor: "1m"}
	st.Observe(checksandalerts.Observation{Status: "failed", At: now, Message: "command exited 1", ExitCode: &code, Stderr: "disk full"}, timing, false)
	st.Observe(checksandalerts.Observation{Status: "failed", At: now.Add(30 * time.Minute), Message: "command exited 1", ExitCode: &code, Stderr: "permission denied"}, timing, false)
	rems := st.Reminders(map[string]checksandalerts.Destination{"ops": {AlertSeverities: testhelpers.AllSeverities, RemindEvery: "1h"}}, now.Add(time.Hour))
	if len(rems) != 1 {
		t.Fatalf("expected 1 reminder, got %+v", rems)
	}
	rems[0].Node = "web-1"
	rems[0].WriteAlertTexts(rems, "")
	if strings.Contains(rems[0].Body, "disk full") {
		t.Fatalf("expected stale opening stderr omitted on reminder even when message matches, got:\n%s", rems[0].Body)
	}
}
