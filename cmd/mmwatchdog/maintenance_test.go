package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/incidents"
)

func TestMaintenanceWithoutStartAndEndAlertsCommand(t *testing.T) {
	socket := filepath.Join(os.TempDir(), "mmwatchdog-"+incidents.ID()+".sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	window := checksandalerts.Window{Until: time.Now().Add(time.Hour), WithoutMaintenanceOnAndOffAlerts: true, WithoutRebootAlert: true}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			json.NewEncoder(w).Encode([]checksandalerts.Event{{Type: "maintenance_on", Maintenance: &window, Message: "maintenance " + window.Describe()}})
			return
		}
		var request struct {
			WithoutMaintenanceOnAndOffAlerts bool `json:"without_maintenance_on_and_off_alerts"`
			WithoutRebootAlert               bool `json:"without_reboot_alert"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.WithoutMaintenanceOnAndOffAlerts || !request.WithoutRebootAlert {
			t.Error("quiet choice did not reach daemon", request, err)
		}
		json.NewEncoder(w).Encode(map[string]any{"maintenance": window})
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	output, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	original := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = original }()
	if err := run([]string{"maintenance", "on", "app", "--for", "1h", "--without-maintenance-on-and-off-alerts", "--without-reboot-alert", "--socket", socket}); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(map[string]any{"maintenance": map[string]checksandalerts.Window{"app": window}})
	if err := printStatus(status, "", false); err != nil {
		t.Fatal(err)
	}
	if err := printStatus(status, "", true); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"events", "--socket", socket}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"events", "--json", "--socket", socket}); err != nil {
		t.Fatal(err)
	}
	output.Seek(0, 0)
	text, _ := os.ReadFile(output.Name())
	for _, expected := range []string{"Maintenance start and end are not announced.", "Maintenance on: app", "; maintenance start and end are not announced", `"without_maintenance_on_and_off_alerts": true`} {
		if !strings.Contains(string(text), expected) {
			t.Fatalf("missing %q in %s", expected, text)
		}
	}
}

func TestMaintenanceOmitsWithoutRebootAlertWhenUnset(t *testing.T) {
	socket := filepath.Join(os.TempDir(), "mmwatchdog-"+incidents.ID()+".sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(map[string]any{"maintenance": checksandalerts.Window{Until: time.Now().Add(time.Hour)}})
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	if err := run([]string{"maintenance", "on", "app", "--for", "1h", "--without-maintenance-on-and-off-alerts", "--socket", socket}); err != nil {
		t.Fatal(err)
	}
	if _, present := raw["without_reboot_alert"]; present {
		t.Fatalf("without_reboot_alert must be omitted when flag is unset so newer CLI works against older running daemon during upgrade: %v", raw)
	}
}

func TestFriendlySocketErrorAndStatusSummary(t *testing.T) {
	permErr := friendlySocketError("/run/mmwatchdog/mmwatchdog.sock", os.ErrPermission)
	if !strings.Contains(permErr.Error(), "permission denied; run with sudo") {
		t.Fatalf("unexpected permission error: %v", permErr)
	}
	missingErr := friendlySocketError("/run/mmwatchdog/mmwatchdog.sock", os.ErrNotExist)
	if !strings.Contains(missingErr.Error(), "mmwatchdog is not running") {
		t.Fatalf("unexpected not-running error: %v", missingErr)
	}
	okSummary := statusSummaryLine([]string{"a/one", "b/two"}, map[string]incidents.CheckStatus{
		"a/one": {State: "ok"},
		"b/two": {State: "ok"},
	})
	if okSummary != "2 checks: all ok" {
		t.Fatalf("ok summary = %q", okSummary)
	}
	failSummary := statusSummaryLine([]string{"a/one", "b/two", "c/three"}, map[string]incidents.CheckStatus{
		"a/one":   {State: "ok"},
		"b/two":   {State: "failed"},
		"c/three": {State: "unknown"},
	})
	if failSummary != "3 checks: 1 ok, 1 failed (b/two), 1 unknown (c/three)" {
		t.Fatalf("fail summary = %q", failSummary)
	}
}
