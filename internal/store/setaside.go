package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/config"
	"mmwatchdog/internal/incidents"
	"mmwatchdog/internal/primitives"
)

// Setting findings aside on the hub. An entry of set_aside_findings.yml
// covers each open node incident below sos whose check, finding, and exact
// finding equal the entry's (config.SetAsideFindings.Covering). A covered
// node incident stays in fleet_node_incidents with the entry's key and
// reason (set_aside_entry, set_aside_reason) and is in no destination's
// set, so no alert, reminder, update, or closing alert goes out for it.
//
// Whether an entry covers a node incident is settled each time the hub
// learns something of the incident (settleCoverage): an alert of it, a
// report that shows it, and at every start and reload against every node
// incident (SettleSetAsideFindings). Each change is applied to every
// destination's set together (applyCoverageChanges): a newly covered
// incident leaves the sets, and a destination whose set for the key
// becomes empty gets one closed_without_recovery; incidents no longer
// covered join the sets, and each destination gets one opening alert for
// each key. The rules are in docs/changing-mmwatchdog/design/fleet.md under
// "Set a finding aside".

// nodeIncident is a row of fleet_node_incidents, as setting aside needs it.
type nodeIncident struct {
	reporter, incident, key, node, checkGroup, check, finding, exactFinding, severity string
	sendAlertsOnlyToDestinations                                                      *[]string
	alertText                                                                         *checksandalerts.AlertText
	opened                                                                            int64
	// entry and reason are the key and the reason of the set-aside entry
	// that covers the incident, or "".
	entry, reason string
}

const nodeIncidentColumns = "reporter, incident_id, incident_key, node, check_group, check_name, finding, exact_finding, alert_severity, send_alerts_only_to_destinations, alert_text, opened, set_aside_entry, set_aside_reason"

func scanNodeIncident(scan func(...any) error) (nodeIncident, error) {
	var n nodeIncident
	var destinations, alertTextRaw string
	e := scan(&n.reporter, &n.incident, &n.key, &n.node, &n.checkGroup, &n.check, &n.finding, &n.exactFinding, &n.severity, &destinations, &alertTextRaw, &n.opened, &n.entry, &n.reason)
	if e == nil && destinations != "" {
		n.sendAlertsOnlyToDestinations = &[]string{}
		e = json.Unmarshal([]byte(destinations), n.sendAlertsOnlyToDestinations)
	}
	if e == nil && alertTextRaw != "" {
		n.alertText = parseAlertTextColumn(alertTextRaw)
	}
	return n, e
}

func alertTextColumn(a *checksandalerts.AlertText) string {
	if a == nil {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func parseAlertTextColumn(raw string) *checksandalerts.AlertText {
	if raw == "" {
		return nil
	}
	var a checksandalerts.AlertText
	if json.Unmarshal([]byte(raw), &a) != nil {
		return nil
	}
	return a.Clone()
}

// destinationsColumn is how fleet_node_incidents keeps the destinations
// that an incident's check names: "" when it names none, so its alerts go
// by severity.
func destinationsColumn(destinations *[]string) string {
	if destinations == nil {
		return ""
	}
	b, _ := json.Marshal(*destinations)
	return string(b)
}

// coverageChange is a node incident that a set-aside entry now covers, or
// no longer covers, with the reason of that entry.
type coverageChange struct {
	nodeIncident
	covered bool
	reason  string
}

// settleCoverage records which entry of setAside covers the node incident
// n now, and returns the change when one starts or stops covering it. A
// change from one entry to another is no change of coverage.
func settleCoverage(tx *sql.Tx, setAside config.SetAsideFindings, n nodeIncident) (*coverageChange, error) {
	key, reason := "", ""
	if entry, covered := setAside.Covering(n.checkGroup+"/"+n.check, n.finding, n.exactFinding, n.severity); covered {
		key, reason = entry.Key(), entry.Reason
	}
	if key == n.entry && reason == n.reason {
		return nil, nil
	}
	if _, e := tx.Exec("UPDATE fleet_node_incidents SET set_aside_entry=?, set_aside_reason=? WHERE reporter=? AND incident_id=?", key, reason, n.reporter, n.incident); e != nil {
		return nil, e
	}
	switch {
	case key != "" && n.entry == "":
		return &coverageChange{nodeIncident: n, covered: true, reason: reason}, nil
	case key == "" && n.entry != "":
		return &coverageChange{nodeIncident: n, covered: false, reason: n.reason}, nil
	}
	return nil, nil
}

// settleCoverageOf is settleCoverage for the node incident of reporter with
// the ID incident, as the hub holds it now. It also returns the reason
// that covers the incident now, or "".
func settleCoverageOf(tx *sql.Tx, setAside config.SetAsideFindings, reporter, incident string) (*coverageChange, string, error) {
	n, e := scanNodeIncident(tx.QueryRow("SELECT "+nodeIncidentColumns+" FROM fleet_node_incidents WHERE reporter=? AND incident_id=?", reporter, incident).Scan)
	if e != nil {
		return nil, "", e
	}
	change, e := settleCoverage(tx, setAside, n)
	if e != nil {
		return nil, "", e
	}
	entry, _ := setAside.Covering(n.checkGroup+"/"+n.check, n.finding, n.exactFinding, n.severity)
	return change, entry.Reason, nil
}

// SettleSetAsideFindings puts setAside, the entries of
// set_aside_findings.yml, in force on the hub, at a start and at each
// reload, and settles them against every open node incident that the hub
// knows, so that a file changed while the hub was stopped takes effect at
// its start.
func (s *Store) SettleSetAsideFindings(setAside config.SetAsideFindings, destinations map[string]checksandalerts.Destination, now time.Time) error {
	s.setAside.Store(&setAside)
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	rows, e := tx.Query("SELECT " + nodeIncidentColumns + " FROM fleet_node_incidents ORDER BY reporter, incident_id")
	if e != nil {
		return e
	}
	held := []nodeIncident{}
	for rows.Next() {
		n, e := scanNodeIncident(rows.Scan)
		if e != nil {
			_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
			return e
		}
		held = append(held, n)
	}
	_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
	if e = rows.Err(); e != nil {
		return e
	}
	changes := []coverageChange{}
	for _, n := range held {
		change, e := settleCoverage(tx, setAside, n)
		if e != nil {
			return e
		}
		if change != nil {
			changes = append(changes, *change)
		}
	}
	from := QueuedBy{Role: FleetHubSender, Node: s.Node, FleetIdentity: s.FleetIdentity, NewlyAffectedNodesEvery: s.newlyAffectedNodesEvery(), SetAsideFindings: setAside, Now: now}
	if e = applyCoverageChanges(tx, now.UnixNano(), changes, destinations, from, now); e != nil {
		return e
	}
	if e = scheduleGroupedReminders(tx, destinations, now); e != nil {
		return e
	}
	return tx.Commit()
}

// applyCoverageChanges applies changes of coverage to the set of every
// destination. The incidents no longer covered are applied first, all
// together: each joins the set of every destination that its alerts go to,
// and each destination gets one opening alert for each key, with the note
// "an earlier exact finding was set aside: REASON". Then each newly covered
// incident leaves every set, its row deleted rather than left resolved, and
// a destination whose set for the key becomes empty, and that got the key,
// gets one closed_without_recovery, "Set aside after investigation: REASON".
func applyCoverageChanges(tx *sql.Tx, at int64, changes []coverageChange, destinations map[string]checksandalerts.Destination, from QueuedBy, now time.Time) error {
	if len(changes) == 0 {
		return nil
	}
	for _, name := range checksandalerts.Names(destinations) {
		dest := destinations[name]
		set, _ := IncidentSetOf(name, dest)
		opening := map[string][]coverageChange{}
		for _, c := range changes {
			if c.covered || !config.GoesTo(name, dest, checksandalerts.Event{Type: "failed", AlertSeverity: c.severity, SendAlertsOnlyToDestinations: c.sendAlertsOnlyToDestinations}, destinations) {
				continue
			}
			if _, e := tx.Exec(`INSERT OR IGNORE INTO fleet_incident_set(destination,alert_source,reporter,incident_id,incident_key,check_group,check_name,finding,node,opened,alert_severity,state,changed,grouped_by_exact_finding) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1)`,
				set.with(c.reporter, c.incident, c.key, c.checkGroup, c.check, c.finding, c.node, c.opened, c.severity, FleetIncidentOpen, now.UnixNano())...); e != nil {
				return e
			}
			opening[c.key] = append(opening[c.key], c)
		}
		closing := map[string][]coverageChange{}
		for _, c := range changes {
			if !c.covered {
				continue
			}
			var state int
			e := tx.QueryRow("SELECT state FROM fleet_incident_set WHERE "+inSet+" AND reporter=? AND incident_id=?", set.with(c.reporter, c.incident)...).Scan(&state)
			if e == sql.ErrNoRows {
				continue
			}
			if e == nil {
				_, e = tx.Exec("DELETE FROM fleet_incident_set WHERE "+inSet+" AND reporter=? AND incident_id=?", set.with(c.reporter, c.incident)...)
			}
			if e == nil {
				_, e = tx.Exec("DELETE FROM incident_alert_destinations WHERE incident_id=? AND destination=?", c.incident, name)
			}
			if e != nil {
				return e
			}
			if state == FleetIncidentOpen {
				closing[c.key] = append(closing[c.key], c)
			}
		}
		for _, key := range checksandalerts.Names(closing) {
			if len(opening[key]) > 0 {
				continue
			}
			if e := set.closeSetAside(tx, at, name, dest, key, closing[key], from, now); e != nil {
				return e
			}
		}
		for _, key := range checksandalerts.Names(opening) {
			if e := set.openNoLongerSetAside(tx, at, name, dest, key, opening[key], from, now); e != nil {
				return e
			}
		}
	}
	for _, c := range changes {
		if c.covered {
			continue
		}
		failure := checksandalerts.Event{Type: "failed", AlertSeverity: c.severity, SendAlertsOnlyToDestinations: c.sendAlertsOnlyToDestinations}
		if e := RememberIncidentDestinations(tx, at, failure, []checksandalerts.Event{{Incident: c.incident}}, destinations); e != nil {
			return e
		}
	}
	return nil
}

// closeSetAside closes the key for the destination name after the
// incidents covered, the last of its open incidents, left the set: the
// destination gets one closed_without_recovery when it got the key, and
// the key starts over, as after any closing alert.
func (set IncidentSet) closeSetAside(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, key string, covered []coverageChange, from QueuedBy, now time.Time) error {
	if open, e := set.hasOpen(tx, key, ""); e != nil || open {
		return e
	}
	sent, e := set.keySent(tx, key)
	if e != nil {
		return e
	}
	if e = set.startKeyOver(tx, key, now); e != nil {
		return e
	}
	if len(sent) == 0 {
		return nil
	}
	first := covered[0] //nolint:nilaway // the only caller passes closing[key] for a key of closing, whose entries are only appended to.
	about := checksandalerts.Event{Node: first.reporter, CheckGroup: first.checkGroup, Check: first.check, Finding: first.finding, Incident: first.incident, ExactFinding: first.exactFinding, AlertText: first.alertText.Clone(), AlertSeveritiesSentForIncident: sent}
	nodes, reasons := []string{}, []string{}
	for _, c := range covered {
		if !slices.Contains(nodes, c.node) {
			nodes = append(nodes, c.node)
		}
		if !slices.Contains(reasons, c.reason) {
			reasons = append(reasons, c.reason)
		}
	}
	slices.Sort(nodes)
	return set.queueSetAsideClosing(tx, at, name, dest, key, setAsideClosingAlert(about, nodes, key, strings.Join(reasons, "; "), from, now), from)
}

// startKeyOver ends the key for the set's destination with a set-aside
// closing alert, which the caller queues: the key starts over, as after any
// closing alert, and keeps the time of that alert, so an incident of the key
// that opened before it and that a later report shows has its failure sent
// again (IncidentSet.reconcile).
func (set IncidentSet) startKeyOver(tx *sql.Tx, key string, now time.Time) error {
	if _, e := tx.Exec(`INSERT INTO fleet_incident_keys(destination,alert_source,incident_key,alert_severities_sent,last_closing_alert_at) VALUES(?,?,?,'',?)
 ON CONFLICT(destination,alert_source,incident_key) DO UPDATE SET alert_severities_sent='', last_closing_alert_at=excluded.last_closing_alert_at, announced_alert_severity='', announced_exact_findings='[]', next_update_due=0, next_reminder_due=0`, set.with(key, now.UnixNano())...); e != nil {
		return e
	}
	if _, e := tx.Exec(`DELETE FROM incident_alert_destinations WHERE destination=? AND incident_id IN (
 SELECT incident_id FROM fleet_incident_set WHERE `+inSet+` AND incident_key=? AND state=?)`, append([]any{set.Destination}, set.with(key, fleetIncidentClosed)...)...); e != nil {
		return e
	}
	if _, e := tx.Exec("UPDATE fleet_incident_set SET state=?, changed=? WHERE "+inSet+" AND incident_key=? AND state=?", append([]any{fleetIncidentResolved, now.UnixNano()}, set.with(key, fleetIncidentClosed)...)...); e != nil {
		return e
	}
	// The pending changes of every row of the key, also of one resolved by
	// an earlier resolved-sos, belong to the key that closes; an update of
	// the key that opens again names none of them.
	_, e := tx.Exec("UPDATE fleet_incident_set SET pending_change='' WHERE "+inSet+" AND incident_key=? AND pending_change!=''", set.with(key)...)
	return e
}

// openNoLongerSetAside applies to the destination name the incidents of the
// key that a set-aside entry no longer covers, which joined its set, by the
// rules of grouping by exact finding. An incident whose exact finding the
// destination has at its severity already is covered growth for the key's
// next update. The others get one opening alert, with the note "an earlier
// exact finding was set aside: REASON", that names each of their exact
// findings with its nodes, as far as the message's bound allows. The alert
// announces the exact findings that it names, and only those; the incidents
// of the others are growth for the next update, which names them as new.
func (set IncidentSet) openNoLongerSetAside(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, key string, members []coverageChange, from QueuedBy, now time.Time) error {
	hub := from.hub()
	slices.SortFunc(members, func(a, b coverageChange) int { return strings.Compare(a.node, b.node) })
	a, e := set.announcement(tx, key)
	if e != nil {
		return e
	}
	byExactFinding, exactFindings, growth := map[string][]coverageChange{}, []string{}, []coverageChange{}
	for _, c := range members {
		if a.covers(c.severity, c.exactFinding) {
			growth = append(growth, c)
			continue
		}
		if byExactFinding[c.exactFinding] == nil {
			exactFindings = append(exactFindings, c.exactFinding)
		}
		byExactFinding[c.exactFinding] = append(byExactFinding[c.exactFinding], c)
	}
	// opening is the alert that names the exact findings named, without
	// their blocks.
	opening := func(named []string) checksandalerts.Event {
		events, reasons, highest := []checksandalerts.Event{}, []string{}, ""
		for _, exactFinding := range named {
			for _, c := range byExactFinding[exactFinding] {
				events = append(events, checksandalerts.Event{ID: incidents.ID(), Type: "failed", Incident: c.incident, Node: c.reporter, CheckGroup: c.checkGroup, Check: c.check, Finding: c.finding,
					ExactFinding: c.exactFinding, AlertSeverity: c.severity, SendAlertsOnlyToDestinations: c.sendAlertsOnlyToDestinations, AlertText: c.alertText.Clone(), At: time.Unix(0, c.opened).UTC()})
				if !slices.Contains(reasons, c.reason) {
					reasons = append(reasons, c.reason)
				}
				highest = config.HigherSeverity(highest, c.severity)
			}
		}
		slices.SortFunc(events, func(a, b checksandalerts.Event) int { return strings.Compare(a.Node, b.Node) })
		note := "an earlier version of this finding was set aside: " + strings.Join(reasons, "; ")
		alert := events[0]
		if len(events) == 1 {
			alert.Message = alert.ExactFinding + "; " + note
		} else {
			alert = Combine(events, hub)
			alert.ExactFinding = named[0]
			alert.Message += "; " + note
		}
		alert.AlertSeverity = highest
		alert.FleetIncidentKey = checksandalerts.ScopeFleetIncidentKey(checksandalerts.FleetIncidentKey(key), from.Node, from.FleetIdentity)
		alert.WriteAlertTexts(events, hub)
		return alert
	}
	// The exact findings that the alert names, each with its nodes, inside
	// the bound of the whole message: the alert's text as it goes out, the
	// first line that MMHotline gets in front of it, and the line that says
	// who sent it. The estimate counts the alert's own text with every exact
	// finding; with fewer, that text can name other nodes, so the alert as
	// built is checked too, and each exact finding that does not fit whole
	// goes in the next update. The first one is always named.
	blocks := []string{}
	for _, exactFinding := range exactFindings {
		nodes := []string{}
		for _, c := range byExactFinding[exactFinding] {
			nodes = append(nodes, c.node)
		}
		blocks = append(blocks, exactFinding+"\n  on "+countNodes(len(nodes))+": "+namedNodes(nodes))
	}
	around := checksandalerts.ExactFindingLimit + len(from.SentBy()) + 2
	named := len(exactFindings)
	if named > 0 {
		budget := UpdateMessageLimit - len(opening(exactFindings).Body) - around
		for i, block := range blocks {
			if budget -= len(block) + 1; budget < 0 && i > 0 {
				named = i
				break
			}
		}
	}
	var alert checksandalerts.Event
	for ; named > 0; named-- {
		alert = opening(exactFindings[:named])
		// An alert of several nodes names each exact finding with its nodes,
		// also a single one: its own text names none.
		if alert.NodeCount > 1 || named > 1 {
			alert.Body = strings.Join(append([]string{alert.Body}, blocks[:named]...), "\n")
		}
		if named == 1 || len(alert.Body)+around <= UpdateMessageLimit {
			break
		}
	}
	for _, rest := range exactFindings[named:] {
		growth = append(growth, byExactFinding[rest]...)
	}
	exactFindings = exactFindings[:named]
	for _, c := range growth {
		if e = set.markPending(tx, key, c.reporter, c.incident, pendingJoined, c.severity, from, now); e != nil {
			return e
		}
	}
	// The node's own exact_finding_changed of this exact finding, when it
	// arrives after the report that brought it, has nothing new to say to a
	// destination that still holds this announcement or has the node in a
	// pending update (groupedOpening).
	for _, c := range members {
		if _, e = tx.Exec("UPDATE fleet_node_incidents SET exact_finding_sequence_named=exact_finding_sequence WHERE reporter=? AND incident_id=?", c.reporter, c.incident); e != nil {
			return e
		}
	}
	if len(exactFindings) == 0 {
		return nil
	}
	for _, exactFinding := range exactFindings {
		for _, c := range byExactFinding[exactFinding] {
			if e = set.announce(tx, key, c.severity, c.exactFinding, remindEvery(dest), now); e != nil {
				return e
			}
		}
	}
	if e = set.recordSent(tx, key, alert.AlertSeverity); e != nil {
		return e
	}
	return queueToDestination(tx, at, name, dest, key, alert, from, key)
}

// namedNodes names up to CombinedNames of nodes and counts the rest.
func namedNodes(nodes []string) string {
	names := strings.Join(nodes[:min(len(nodes), CombinedNames)], ", ")
	if more := len(nodes) - CombinedNames; more > 0 {
		names += fmt.Sprintf(", and %d more", more)
	}
	return names
}

// setAsideClosingAlert is the closed_without_recovery that tells a
// destination that the key's incidents on nodes are set aside after an
// investigation: "Set aside after investigation: REASON". about is the
// first incident, with the severities that the destination got for it or
// for its key.
func setAsideClosingAlert(about checksandalerts.Event, nodes []string, key, reason string, from QueuedBy, now time.Time) checksandalerts.Event {
	e := checksandalerts.Event{ID: incidents.ID(), Type: "closed_without_recovery", Node: about.Node, CheckGroup: about.CheckGroup, Check: about.Check, Finding: about.Finding, Incident: about.Incident,
		AlertSeverity: config.HighestSeverity(about.AlertSeveritiesSentForIncident), AlertSeveritiesSentForIncident: about.AlertSeveritiesSentForIncident, AlertText: about.AlertText.Clone(), At: now,
		FleetIncidentKey: checksandalerts.ScopeFleetIncidentKey(checksandalerts.FleetIncidentKey(key), from.Node, from.FleetIdentity), ExactFinding: about.ExactFinding}
	e.Message = "Set aside after investigation: " + reason
	titleParts := append([]checksandalerts.TitlePart{checksandalerts.NameTitlePart(about.Node), checksandalerts.WordsTitlePart(": ")}, checksandalerts.SubjectTitleParts(e)...)
	titleParts = append(titleParts, checksandalerts.WordsTitlePart(" set aside after investigation"))
	if len(nodes) > 1 {
		e.Node, e.Incident = from.Node, ""
		e.NodeCount = len(nodes)
		e.Nodes = nodes[:min(len(nodes), CombinedNames)]
		titleParts = append(checksandalerts.SubjectTitleParts(e), checksandalerts.WordsTitlePart(" set aside after investigation on "+countNodes(len(nodes))))
	}
	e.Title, e.TitleWasShortened = checksandalerts.FitTitle(titleParts)
	e.WriteTitleWithAlertSeverity()
	lines := []string{e.Message}
	if len(nodes) > 1 {
		names := strings.Join(e.Nodes, ", ")
		if more := len(nodes) - len(e.Nodes); more > 0 {
			names += fmt.Sprintf(", and %d more", more)
		}
		lines = append(lines, "on "+countNodes(len(nodes))+": "+names)
	}
	e.Body = primitives.AsReadableLines(strings.Join(lines, "\n"))
	return e
}

// queueSetAsideClosing queues a set-aside closing alert for the destination
// name: for the mmhotline destination as MMHotline's resolution.
func (set IncidentSet) queueSetAsideClosing(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, key string, closing checksandalerts.Event, from QueuedBy) error {
	if dest.MMHotline() != nil {
		// The resolution goes under each MMHotline alert source that the
		// key reached, so an incident a node opened on the node source closes.
		return set.queueMMHotlineAlerts(tx, at, name, dest, key, []checksandalerts.Event{MMHotlineEvent(closing, closing.ID, closing.FleetIncidentKey, "resolved-"+closing.AlertSeverity, closing.Title, []string{closing.Body, from.SentBy()})}, closesKey)
	}
	return queueEvent(tx, at, name, dest, closing)
}

func countNodes(n int) string {
	if n == 1 {
		return "1 node"
	}
	return fmt.Sprintf("%d nodes", n)
}
