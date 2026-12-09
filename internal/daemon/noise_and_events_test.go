package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/config"
	"mmwatchdog/internal/fleet"
	"mmwatchdog/internal/incidents"
	"mmwatchdog/internal/testhelpers"
)

func TestSchedulerDoesNotReportCapacityUnavailableWhileCheckIsRunning(t *testing.T) {
	t.Parallel()
	p, c := daemonConfig(t)
	c.CheckGroups = map[string]checksandalerts.CheckGroup{
		"desk": {
			Timing: checksandalerts.Timing{CheckEvery: "5s", TimeLimitPerRun: "4s", AlertAfterFailingFor: "0s", AlertAfterCannotCheckFor: "0s", RecoveredAfterHealthyFor: "1m"},
			Check:  checksandalerts.Check{Inputs: &checksandalerts.Shell{Script: "true"}, AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "info"}},
		},
	}
	writeConfig(t, p, c)
	d, err := NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	now := time.Now().UTC()
	const key = "desk/shell"
	d.mu.Lock()
	d.snapshot.Checks[key].Observe(checksandalerts.Observation{Status: "ok", At: now.Add(-10 * time.Second), Message: "ok"}, d.checks[key].def.Timing, false)
	// Simulate the race window where observe() owns rc.running == true, while
	// d.runsInProgress[key] is nil (before execute registers it or after runCheck
	// clears it while observe waits for d.mu).
	d.checks[key].running = true
	d.checks[key].next = now.Add(-6 * time.Second)
	d.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.schedule(ctx, now)
	d.workers.Wait()

	d.mu.Lock()
	last := d.snapshot.Checks[key].Last
	cannotCheck := d.snapshot.Checks[key].CannotCheckIncident.Incident
	d.mu.Unlock()
	if last.Status != "ok" || cannotCheck != "" {
		t.Fatalf("running check falsely marked unknown: last=%+v cannot_check=%q", last, cannotCheck)
	}
}

func TestAlertAfterCannotCheckForDefaultsAndInheritance(t *testing.T) {
	t.Parallel()
	c, err := config.Load(testhelpers.ConfigFile(t, `check_groups:
  zero_group:
    check_every: 5s
    time_limit_per_run: 4s
    alert_after_failing_for: 0s
    recovered_after_healthy_for: 1m
    checks:
      default_buffered:
        log_lines: {log_file_path: /var/log/a.log, fail_when_a_new_line_contains: ERR}
        alert_severity: info
      explicit_zero:
        shell: 'true'
        alert_after_cannot_check_for: 0s
        alert_severity: warn
      explicit_five:
        shell: 'true'
        alert_after_cannot_check_for: 5m
        alert_severity: warn
  short_fail_group:
    check_every: 5s
    time_limit_per_run: 4s
    alert_after_failing_for: 5s
    recovered_after_healthy_for: 1m
    checks:
      named_event:
        log_lines: {log_file_path: /var/log/b.log, fail_when_a_new_line_contains: ERR}
        alert_severity: warn
      normal_check:
        shell: 'true'
        alert_severity: warn
  group_override:
    check_every: 10s
    time_limit_per_run: 5s
    alert_after_failing_for: 0s
    alert_after_cannot_check_for: 3m
    recovered_after_healthy_for: 0s
    shell: 'true'
    alert_severity: warn
  direct_event:
    check_every: 1m
    time_limit_per_run: 10s
    recovered_after_healthy_for: 10m
    out_of_memory_kills: {fail_when: the_kernel_kills_a_process_for_lack_of_memory}
    alert_severity: warn
`))
	if err != nil {
		t.Fatal(err)
	}
	defs := config.CheckDefinitions(c)
	want := map[string]time.Duration{
		"zero_group/default_buffered":      2 * time.Minute,
		"zero_group/explicit_zero":         0,
		"zero_group/explicit_five":         5 * time.Minute,
		"short_fail_group/named_event":     2 * time.Minute,
		"short_fail_group/normal_check":    5 * time.Second,
		"group_override/shell":             3 * time.Minute,
		"direct_event/out_of_memory_kills": 2 * time.Minute,
	}
	for key, expected := range want {
		if got := defs[key].Timing.CannotCheckAlertAfter(); got != expected {
			t.Errorf("%s: CannotCheckAlertAfter() = %s, want %s (timing=%+v)", key, got, expected, defs[key].Timing)
		}
	}
	// Heartbeat groups reject alert_after_cannot_check_for.
	_, err = config.Load(testhelpers.ConfigFile(t, `heartbeat_receiver: {listen_on_address: '127.0.0.1:8444', tls_certificate_file: /c, tls_private_key_file: /k}
check_groups:
  hb:
    alert_after_cannot_check_for: 1m
    heartbeat: {max_time_between_heartbeats: 1h, expected_bearer_token_file: /t}
    alert_severity: warn
`))
	if err == nil || !strings.Contains(err.Error(), "alert_after_cannot_check_for") {
		t.Fatalf("expected heartbeat rejection for alert_after_cannot_check_for, got %v", err)
	}
}

func TestOneShotEventDoesNotEnterFleetIncidentSetOrSendRecovery(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer server.Close()

	p, c := daemonConfig(t)
	secret := filepath.Join(t.TempDir(), "mmhotline-secret")
	if err := os.WriteFile(secret, []byte(strings.Repeat("a", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	c.Alerts.Destinations = map[string]checksandalerts.Destination{
		"hotline": {
			AlertSeverities: testhelpers.AllSeverities,
			Inputs: &checksandalerts.MMHotlineDestination{
				URL:               server.URL,
				AlertSourceID:     "hub",
				SigningSecretFile: secret,
			},
			TimeLimitPerDeliveryAttempt: "5s",
		},
	}
	c.CheckGroups = map[string]checksandalerts.CheckGroup{
		"desk_warn": {
			Timing: checksandalerts.Timing{CheckEvery: "5s", TimeLimitPerRun: "4s", AlertAfterFailingFor: "0s", RecoveredAfterHealthyFor: "1m"},
			Checks: map[string]checksandalerts.NamedCheck{
				"wrong_code": {Check: checksandalerts.Check{Inputs: &checksandalerts.LogLines{LogFilePath: "/var/log/a.log", FailWhenANewLineContains: "FAIL"}, AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "warn"}}},
			},
		},
		"desk_sos": {
			Timing: checksandalerts.Timing{CheckEvery: "5s", TimeLimitPerRun: "4s", AlertAfterFailingFor: "0s", RecoveredAfterHealthyFor: "1m"},
			Checks: map[string]checksandalerts.NamedCheck{
				"lockout": {Check: checksandalerts.Check{Inputs: &checksandalerts.LogLines{LogFilePath: "/var/log/b.log", FailWhenANewLineContains: "BAN"}, AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "sos"}}},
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
	apply := func(key, status, msg string, at time.Time) {
		t.Helper()
		d.mu.Lock()
		ev := d.snapshot.Checks[key].Observe(checksandalerts.Observation{Status: status, At: at, Message: msg}, d.checks[key].def.Timing, false)
		err := d.record(ev)
		d.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Fire both one-shot checks.
	apply("desk_warn/wrong_code", "failed", "1 line matched", now)
	apply("desk_sos/lockout", "failed", "laptop banned", now)

	// ReportedCheckOf must NOT expose FailureIncident for one-shot events so hub
	// report reconciliation never synthesizes a recovered alert.
	d.mu.Lock()
	reported := fleet.ReportedCheckOf(incidents.CheckStatus{CheckState: *d.snapshot.Checks["desk_warn/wrong_code"], State: "failed"})
	d.mu.Unlock()
	if reported.FailureIncident != nil {
		t.Fatalf("one-shot event exposed FailureIncident in ReportedCheck: %+v", reported.FailureIncident)
	}

	// Reminders and cooldown expiry must not emit any reminder or recovery alert.
	if rem := d.remind(now.Add(10 * time.Minute)); len(rem) != 0 {
		t.Fatalf("one-shot event produced reminders: %+v", rem)
	}
	apply("desk_warn/wrong_code", "ok", "no new lines", now.Add(10*time.Second))
	apply("desk_warn/wrong_code", "ok", "no new lines", now.Add(2*time.Minute))
	apply("desk_sos/lockout", "ok", "no new lines", now.Add(10*time.Second))
	apply("desk_sos/lockout", "ok", "no new lines", now.Add(2*time.Minute))

	queued := queuedEvents(t, d)
	if len(queued) != 2 {
		t.Fatalf("expected exactly 2 queued one-shot alerts (no recoveries), got %d: %+v", len(queued), queued)
	}
	var warnAlert, sosAlert *checksandalerts.MMHotlineAlert
	for _, ev := range queued {
		if ev.Type != "event_occurred" {
			t.Fatalf("unexpected queued event type %q", ev.Type)
		}
		a := ev.MMHotlineAlert
		if a == nil {
			t.Fatalf("missing MMHotlineAlert on %+v", ev)
		}
		switch a.Severity {
		case "warn":
			warnAlert = a
		case "sos":
			sosAlert = a
		default:
			t.Fatalf("unexpected MMHotline severity %q", a.Severity)
		}
	}
	if warnAlert == nil || warnAlert.SenderIncidentKey != "" {
		t.Fatalf("warn one-shot alert should have empty sender_incident_key: %+v", warnAlert)
	}
	if sosAlert == nil || sosAlert.SenderIncidentKey == "" {
		t.Fatalf("sos one-shot alert should have scoped sender_incident_key: %+v", sosAlert)
	}
	// A fresh burst after the cooldown ends emits a new event_occurred alert.
	apply("desk_warn/wrong_code", "failed", "another line matched", now.Add(3*time.Minute))
	if got := queuedEvents(t, d); len(got) != 3 || got[2].Type != "event_occurred" {
		t.Fatalf("expected fresh event_occurred after cooldown, got %d events: %+v", len(got), got)
	}
	// Verify zero rows leaked into fleet_incident_set.
	var rows int
	if err := d.store.DB.QueryRow("SELECT COUNT(*) FROM fleet_incident_set").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("expected 0 fleet_incident_set rows for one-shot events, got %d", rows)
	}
}

func TestMaintenanceWithoutRebootAlertSuppressesRebootForNamedGroups(t *testing.T) {
	boot := "boot-a"
	setBoot(t, &boot, time.Date(2026, 1, 2, 14, 3, 0, 0, time.UTC))
	p, c := daemonConfig(t)
	c.AlertSeverityWhenThisNodeHasRebooted = "info"
	c.Alerts.Destinations = map[string]checksandalerts.Destination{"ops": {AlertSeverities: testhelpers.AllSeverities, Inputs: &checksandalerts.Webhook{URL: "http://127.0.0.1:9/hook"}, TimeLimitPerDeliveryAttempt: "5s", RemindEvery: "1h"}}
	writeConfig(t, p, c)
	d, err := NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { d.Close() }()

	// Pause only the named group "app" with WithoutRebootAlert + WithoutMaintenanceOnAndOffAlerts.
	d.mu.Lock()
	cand := d.snapshot.Clone()
	w := checksandalerts.Window{Until: time.Now().Add(10 * time.Minute), Reason: "weekly reboot", User: "root", WithoutMaintenanceOnAndOffAlerts: true, WithoutRebootAlert: true}
	cand.Maintenance["app"] = w
	if err := d.control(cand, []checksandalerts.Event{incidents.MaintenanceEvent("maintenance_on", []string{"app"}, w, time.Now(), "maintenance "+w.Describe())}, d.route()); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	d.mu.Unlock()

	d.Close()
	boot = "boot-b"
	d, err = NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	// Reboot was recorded locally, not queued for delivery.
	if got := queued(t, d); len(got) != 0 {
		t.Fatalf("expected reboot to be suppressed by WithoutRebootAlert window, queued=%v", got)
	}
	events, err := d.store.Events(1)
	if err != nil || len(events) != 1 || events[0].Type != "rebooted" {
		t.Fatalf("expected local rebooted event recorded, got %+v err=%v", events, err)
	}

	// Delayed startup after window expiry still suppresses the reboot when the
	// machine booted before Until (booted < Until < now).
	bootedAt := time.Now().UTC().Add(-2 * time.Minute)
	windowUntil := time.Now().UTC().Add(-1 * time.Minute)
	d.mu.Lock()
	cand = d.snapshot.Clone()
	w = checksandalerts.Window{Until: windowUntil, Reason: "weekly reboot delayed start", User: "root", WithoutMaintenanceOnAndOffAlerts: true, WithoutRebootAlert: true}
	cand.Maintenance["app"] = w
	if err := d.control(cand, []checksandalerts.Event{incidents.MaintenanceEvent("maintenance_on", []string{"app"}, w, time.Now(), "maintenance "+w.Describe())}, d.route()); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	d.mu.Unlock()

	d.Close()
	boot = "boot-c"
	setBoot(t, &boot, bootedAt)
	d, err = NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := queued(t, d); len(got) != 0 {
		t.Fatalf("expected delayed-startup reboot within WithoutRebootAlert window to be suppressed, queued=%v", got)
	}
}

func TestUpgradingPriorEventCheckRetiresOldIncidentCleanly(t *testing.T) {
	t.Parallel()
	p, c := daemonConfig(t)
	c.Alerts.Destinations = map[string]checksandalerts.Destination{
		"ops": {
			AlertSeverities:             testhelpers.AllSeverities,
			Inputs:                      &checksandalerts.Webhook{URL: "http://127.0.0.1:9/hook"},
			TimeLimitPerDeliveryAttempt: "5s",
			RemindEvery:                 "1h",
		},
	}
	c.CheckGroups = map[string]checksandalerts.CheckGroup{
		"desk": {
			Timing: checksandalerts.Timing{CheckEvery: "5s", TimeLimitPerRun: "4s", AlertAfterFailingFor: "0s", RecoveredAfterHealthyFor: "1m"},
			Checks: map[string]checksandalerts.NamedCheck{
				"lockout": {Check: checksandalerts.Check{Inputs: &checksandalerts.LogLines{LogFilePath: "/var/log/b.log", FailWhenANewLineContains: "BAN"}, AlertSeveritySettings: checksandalerts.AlertSeveritySettings{AlertSeverity: "sos"}}},
			},
		},
	}
	writeConfig(t, p, c)
	d, err := NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	// Seed state as a node upgraded from an earlier version with an open, announced SOS failure
	// incident and saved log reading position (ModuleState).
	d.mu.Lock()
	st := d.snapshot.Checks["desk/lockout"]
	st.OneShotEvent = false
	st.ModuleState = []byte(`{"offset":42}`)
	st.FailingSince = time.Now().UTC().Add(-30 * time.Second)
	st.FailureIncident = incidents.Track{
		Incident:                 "legacy-inc-1",
		Opened:                   st.FailingSince,
		AlertSeverity:            "sos",
		Announced:                "legacy-inc-1",
		AnnouncedAlertSeverities: []string{"sos"},
	}
	st.Touch()
	if err := d.record(nil); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	d.mu.Unlock()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening reconciles the legacy state to OneShotEvent: true.
	d, err = NewDaemon(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	d.mu.Lock()
	upgraded := d.snapshot.Checks["desk/lockout"]
	oneShot := upgraded.OneShotEvent
	modState := string(upgraded.ModuleState)
	inc := upgraded.FailureIncident.Incident
	d.mu.Unlock()
	if !oneShot {
		t.Fatal("expected OneShotEvent=true after upgrade")
	}
	if modState != `{"offset":42}` {
		t.Fatalf("expected ModuleState preserved across upgrade, got %q", modState)
	}
	if inc != "" {
		t.Fatalf("expected legacy FailureIncident cleared, got %q", inc)
	}
	queued := queuedEvents(t, d)
	if len(queued) != 1 || queued[0].Type != "closed_without_recovery" || queued[0].Incident != "legacy-inc-1" {
		t.Fatalf("expected one closed_without_recovery alert for legacy incident, got %+v", queued)
	}
}
