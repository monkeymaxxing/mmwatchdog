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
)

// Grouping by exact finding on the hub. A finding whose module names its
// exact finding (checksandalerts.HasExactFinding) gets one alert per
// destination and key across the fleet: the first node's failure goes out
// at once, and so does anything new for the destination, a severity above
// the announced one or an exact finding not announced before. Later nodes
// with an announced exact finding at or below the announced severity are
// covered growth: they join the destination's set with a pending mark, and
// one finding_nodes_changed update per key lists them on a shared tick
// (send_newly_affected_nodes_every), or within a minute when it adds sos
// nodes. Every other alert keeps fleet alert grouping's one-minute window.
//
// The data: fleet_node_incidents holds each open node incident that the
// hub knows, with its sequenced exact finding; fleet_incident_set holds,
// for every destination, the membership rows of the incidents routed to
// it, with their pending_change; fleet_incident_keys holds, for each
// destination and key, the announced severity and exact findings, written
// only with the outbox entry that carries them, and when the next update
// and reminder are due. The rules are in the design of grouping by exact
// finding, "The rule, per destination and key".

// The pending change of a membership row: what the key's next update says
// of the node.
const (
	pendingJoined    = "joined"
	pendingChanged   = "changed"
	pendingRecovered = "recovered"
)

// sosUpdateWindow is how long the nodes that an update adds at sos gather
// before the update goes out: as long as fleet alert grouping's window, so
// that sos growth goes out each minute.
const sosUpdateWindow = time.Minute

// UpdateMessageLimit bounds the message and the body of a
// finding_nodes_changed update, inside MMHotline's 16 KiB limit for a
// message. What does not fit is counted, with the command that lists it.
const UpdateMessageLimit = 12 * 1024

// nextSharedTick is the shared tick after now: the next multiple of every
// since 1970-01-01T00:00Z. Every key's updates go out together on it, so a
// triage agent covers them in one run. It counts on the wall clock, which
// is what aligns it to the times that people see.
func nextSharedTick(now time.Time, every time.Duration) time.Time {
	return time.Unix(0, (now.UnixNano()/int64(every)+1)*int64(every)).UTC()
}

// opensOrChanges reports an alert that opens, raises, or changes the exact
// finding of an incident.
func opensOrChanges(eventType string) bool {
	return checksandalerts.Opens(eventType) || eventType == checksandalerts.ExactFindingChanged
}

// nodeIncidentsOfMessage keeps fleet_node_incidents for an alert message
// that the hub sends, standing for members: an alert that opens, raises, or
// changes a node incident records it, and one that closes it removes it.
// It returns the members that count and whether the message is grouped by
// exact finding: every member that counts has an exact finding, the one
// that the hub holds, newer than the alert's when a report brought it. An
// exact_finding_changed older than the exact finding the hub holds does
// not count; one that an opening after a set aside named already counts
// only for a destination where that opening's news is gone
// (groupedOpening). Neither does an alert of an incident that a set-aside entry
// of from covers (fleet_node_incidents.set_aside_entry), nor one that a
// set-aside entry no longer covers below sos: it returns the changes of
// coverage, which the destinations' sets apply instead
// (applyCoverageChanges). A raise to sos of an incident that an entry
// covered goes out as it is: sos is never set aside.
func nodeIncidentsOfMessage(tx *sql.Tx, message checksandalerts.Event, members []checksandalerts.Event, from QueuedBy) ([]checksandalerts.Event, bool, []coverageChange, error) {
	hub := from.hub()
	if message.Type == "reminder" {
		return remindableMembers(tx, members, from.SetAsideFindings)
	}
	opening, closing := opensOrChanges(message.Type), checksandalerts.Closes(message.Type)
	if !opening && !closing {
		return members, false, nil, nil
	}
	kept, grouped, coverage := []checksandalerts.Event{}, true, []coverageChange{}
	for _, m := range members {
		if m.Incident == "" {
			kept, grouped = append(kept, m), false
			continue
		}
		var exactFinding, severity, setAside string
		var sequence int64
		e := tx.QueryRow("SELECT exact_finding, exact_finding_sequence, alert_severity, set_aside_entry FROM fleet_node_incidents WHERE reporter=? AND incident_id=?", m.Node, m.Incident).Scan(&exactFinding, &sequence, &severity, &setAside)
		known := e == nil
		if e != nil && e != sql.ErrNoRows {
			return nil, false, nil, e
		}
		switch {
		case closing:
			exact, seq := exactFinding, sequence
			if m.ExactFinding != "" && (!known || m.ExactFindingSequence >= sequence || exact == "") {
				exact, seq = m.ExactFinding, m.ExactFindingSequence
			}
			if exact != "" {
				m.ExactFinding, m.ExactFindingSequence = exact, seq
			}
			if known {
				if e = preservePendingExactFinding(tx, m.Node, m.Incident, exact); e != nil {
					return nil, false, nil, e
				}
				if _, e = tx.Exec("DELETE FROM fleet_node_incidents WHERE reporter=? AND incident_id=?", m.Node, m.Incident); e != nil {
					return nil, false, nil, e
				}
			}
			// Its alerts never went out, so neither does its closing alert.
			if setAside != "" {
				continue
			}
			kept, grouped = append(kept, m), grouped && checksandalerts.HasExactFinding(m)
			continue
		case known && message.Type == checksandalerts.ExactFindingChanged && m.ExactFindingSequence < sequence:
			// An older exact finding than the node's report brought.
			continue
		case known:
			if m.ExactFindingSequence >= sequence {
				exactFinding, sequence = m.ExactFinding, m.ExactFindingSequence
			}
			// The alert stands for the exact finding that the hub holds,
			// which a newer report may have brought. Its text then names that
			// one first, and says that the rest is from the earlier one.
			if exactFinding != m.ExactFinding {
				m.Message = exactFinding + "\nThe rest of this alert is from an earlier run, when the exact finding was: " + m.ExactFinding + "\n" + m.Message
				m.ExactFinding = exactFinding
				m.WriteAlertTexts([]checksandalerts.Event{m}, hub)
			}
			m.ExactFinding, m.ExactFindingSequence = exactFinding, sequence
			_, e = tx.Exec("UPDATE fleet_node_incidents SET exact_finding=?, exact_finding_sequence=?, alert_severity=?, alert_text=CASE WHEN ?!='' THEN ? ELSE alert_text END WHERE reporter=? AND incident_id=?", exactFinding, sequence, config.HigherSeverity(severity, m.AlertSeverity), alertTextColumn(m.AlertText), alertTextColumn(m.AlertText), m.Node, m.Incident)
		default:
			_, e = tx.Exec(`INSERT INTO fleet_node_incidents(reporter,incident_id,incident_key,node,check_group,check_name,finding,exact_finding,exact_finding_sequence,alert_severity,opened,reminder_eligible,send_alerts_only_to_destinations,alert_text) VALUES(?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
				m.Node, m.Incident, checksandalerts.ReadableFleetIncidentKey(m, checksandalerts.IncidentKind(m.Type), hub), checksandalerts.AlertNode(m, hub), m.CheckGroup, m.Check, m.Finding, m.ExactFinding, m.ExactFindingSequence, m.AlertSeverity, m.At.UnixNano(), destinationsColumn(m.SendAlertsOnlyToDestinations), alertTextColumn(m.AlertText))
		}
		if e != nil {
			return nil, false, nil, e
		}
		change, reason, e := settleCoverageOf(tx, from.SetAsideFindings, m.Node, m.Incident)
		switch {
		case e != nil:
			return nil, false, nil, e
		case reason != "":
			// A newly covered incident leaves the sets that hold it.
			if change != nil {
				coverage = append(coverage, *change)
			}
			continue
		case change != nil && m.AlertSeverity != "sos":
			coverage = append(coverage, *change)
			continue
		}
		kept, grouped = append(kept, m), grouped && checksandalerts.HasExactFinding(m)
	}
	return kept, grouped && len(kept) > 0, coverage, nil
}

// remindableMembers are the members of a reminder that the hub forwards:
// those whose node incident no set-aside entry covers. A covered incident's
// alerts never went out, or went out before the entry closed them, so no
// reminder of it goes out either, whoever made it: a joined node, a 0.1.x
// node, or the hub's own scheduler. A node incident that the hub holds
// carries its coverage (fleet_node_incidents.set_aside_entry); for one
// that the hub has not learned of yet, such as one that a node opened
// directly during a hub outage, the entries of setAside decide from the
// reminder itself. A reminder at sos always goes out: sos is never set
// aside, also not while the hub still holds the incident as covered at a
// lower severity.
func remindableMembers(tx *sql.Tx, members []checksandalerts.Event, setAside config.SetAsideFindings) ([]checksandalerts.Event, bool, []coverageChange, error) {
	kept := []checksandalerts.Event{}
	for _, m := range members {
		var covered bool
		e := tx.QueryRow("SELECT set_aside_entry!='' FROM fleet_node_incidents WHERE reporter=? AND incident_id=?", m.Node, m.Incident).Scan(&covered)
		if e == sql.ErrNoRows {
			_, covered = setAside.Covering(m.CheckGroup+"/"+m.Check, m.Finding, m.ExactFinding, m.AlertSeverity)
		} else if e != nil {
			return nil, false, nil, e
		}
		if !covered || m.AlertSeverity == "sos" {
			kept = append(kept, m)
		}
	}
	return kept, false, nil, nil
}

// keyAnnouncement is what has been announced to one destination for one
// key, and when the key's next update and reminder are due (0: none).
type keyAnnouncement struct {
	severity                       string
	exactFindings                  []string
	nextUpdateDue, nextReminderDue int64
}

// covers reports that the announcement covers an alert at severity with
// exactFinding: the key is announced, at that severity or above, with that
// exact finding.
func (a keyAnnouncement) covers(severity, exactFinding string) bool {
	return a.severity != "" && config.SeverityRank(severity) <= config.SeverityRank(a.severity) && slices.Contains(a.exactFindings, exactFinding)
}

func (set IncidentSet) announcement(tx *sql.Tx, key string) (keyAnnouncement, error) {
	var a keyAnnouncement
	var exactFindings string
	e := tx.QueryRow("SELECT announced_alert_severity, announced_exact_findings, next_update_due, next_reminder_due FROM fleet_incident_keys WHERE "+inSet+" AND incident_key=?", set.with(key)...).Scan(&a.severity, &exactFindings, &a.nextUpdateDue, &a.nextReminderDue)
	if e == sql.ErrNoRows {
		return a, nil
	}
	if e == nil {
		e = json.Unmarshal([]byte(exactFindings), &a.exactFindings)
	}
	return a, e
}

// announce records, in the transaction that queues the alert carrying
// them, that the destination got the key at severity with exactFinding. The
// key's first announcement starts its reminders (remindEvery, 0 for none).
func (set IncidentSet) announce(tx *sql.Tx, key, severity, exactFinding string, remindEvery time.Duration, now time.Time) error {
	a, e := set.announcement(tx, key)
	if e != nil {
		return e
	}
	if a.severity == "" && remindEvery > 0 {
		a.nextReminderDue = now.Add(remindEvery).UnixNano()
	}
	a.severity = config.HigherSeverity(a.severity, severity)
	if exactFinding != "" && !slices.Contains(a.exactFindings, exactFinding) {
		a.exactFindings = append(a.exactFindings, exactFinding)
	}
	b, _ := json.Marshal(append([]string{}, a.exactFindings...))
	_, e = tx.Exec(`INSERT INTO fleet_incident_keys(destination,alert_source,incident_key,alert_severities_sent,last_closing_alert_at,announced_alert_severity,announced_exact_findings,next_reminder_due) VALUES(?,?,?,'',0,?,?,?)
 ON CONFLICT(destination,alert_source,incident_key) DO UPDATE SET announced_alert_severity=excluded.announced_alert_severity, announced_exact_findings=excluded.announced_exact_findings, next_reminder_due=excluded.next_reminder_due`, set.with(key, a.severity, string(b), a.nextReminderDue)...)
	return e
}

// remindEvery is the destination's remind_every for the hub's reminders of
// a grouped key, or 0 when it gets none: never, and an mmhotline
// destination, which gets no reminders.
func remindEvery(dest checksandalerts.Destination) time.Duration {
	if dest.MMHotline() != nil {
		return 0
	}
	return max(dest.RemindEvery.Value(), 0)
}

// markPending marks the membership row of the node incident with change
// for the key's next update, at now (the row's changed), and makes the
// update due: within a minute for a node at sos that joined or changed,
// otherwise on the shared tick. A node that joined stays joined when it
// also changes before the update.
func (set IncidentSet) markPending(tx *sql.Tx, key, reporter, incident, change, severity string, from QueuedBy, now time.Time) error {
	if _, e := tx.Exec("UPDATE fleet_incident_set SET pending_change=CASE WHEN ?='"+pendingChanged+"' AND pending_change='"+pendingJoined+"' THEN pending_change ELSE ? END, changed=? WHERE "+inSet+" AND reporter=? AND incident_id=?", append([]any{change, change, now.UnixNano()}, set.with(reporter, incident)...)...); e != nil {
		return e
	}
	due := nextSharedTick(now, from.newlyAffectedNodesEvery())
	if severity == "sos" && change != pendingRecovered {
		due = now.Add(sosUpdateWindow)
	}
	_, e := tx.Exec(`INSERT INTO fleet_incident_keys(destination,alert_source,incident_key,alert_severities_sent,last_closing_alert_at,next_update_due) VALUES(?,?,?,'',0,?)
 ON CONFLICT(destination,alert_source,incident_key) DO UPDATE SET next_update_due=CASE WHEN next_update_due=0 OR next_update_due>excluded.next_update_due THEN excluded.next_update_due ELSE next_update_due END`, set.with(key, due.UnixNano())...)
	return e
}

// hasOpen reports that some incident of the key is open in the set, and,
// with severity, one at that severity.
func (set IncidentSet) hasOpen(tx *sql.Tx, key, severity string) (bool, error) {
	statement, args := "SELECT EXISTS(SELECT 1 FROM fleet_incident_set WHERE "+inSet+" AND incident_key=? AND state=?", set.with(key, FleetIncidentOpen)
	if severity != "" {
		statement, args = statement+" AND alert_severity=?", append(args, severity)
	}
	var exists bool
	e := tx.QueryRow(statement+")", args...).Scan(&exists)
	return exists, e
}

// queueToDestination queues one alert of the grouped key for the
// destination name: for the mmhotline destination as MMHotline's alert
// (mmhotlineGroupedAlert) under the alert source of the key's incident in
// MMHotline, otherwise as the destination takes it, a reminder replacing
// the undelivered one it supersedes. announces is the key when the alert
// carries its announcement, or "".
func queueToDestination(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, key string, alert checksandalerts.Event, from QueuedBy, announces string) error {
	if dest.MMHotline() != nil {
		set, _ := IncidentSetOf(name, dest)
		var e error
		if alert, e = set.underTheKeysAlertSource(tx, dest, key, mmhotlineGroupedAlert(alert, from)); e != nil {
			return e
		}
	} else {
		if e := replaceQueuedReminder(tx, name, alert); e != nil {
			return e
		}
		if dest.SendOnlyTheAlertTitle {
			alert = alert.OnlyTheTitle()
		}
	}
	target, _ := json.Marshal(destinationForStorage(dest))
	return insertOutbox(tx, at, name, alert, target, announces)
}

// queueGrouped queues an alert message of a grouped key for the
// destination name, standing for members, through the destination's set.
func queueGrouped(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, message checksandalerts.Event, members []checksandalerts.Event, from QueuedBy, now time.Time) error {
	set, _ := IncidentSetOf(name, dest)
	if !checksandalerts.Closes(message.Type) {
		for _, m := range members {
			if e := set.groupedOpening(tx, at, name, dest, m, from, now); e != nil {
				return e
			}
		}
		return nil
	}
	return set.groupedClosing(tx, at, name, dest, message, members, from, now)
}

// groupedOpening applies the alert m that opens, raises, or changes the
// exact finding of a node incident to the destination's set: the
// incident joins the set, and the alert goes out at once when it is new
// for the destination (the key's first alert, a severity above the
// announced one, or an exact finding not announced before), at its own
// severity. Otherwise it is covered growth: the node's membership row is
// marked for the key's next update. An incident that the set holds as
// closed or resolved is over already and changes nothing, and so is any
// alert below the severity that the set holds the incident at: it arrived
// after its own raise.
func (set IncidentSet) groupedOpening(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, m checksandalerts.Event, from QueuedBy, now time.Time) error {
	hub := from.hub()
	key := checksandalerts.ReadableFleetIncidentKey(m, "failed", hub)
	change := pendingChanged
	if m.Type == "failed" {
		change = pendingJoined
	}
	var state int
	var severity string
	e := tx.QueryRow("SELECT state, alert_severity FROM fleet_incident_set WHERE "+inSet+" AND reporter=? AND incident_id=?", set.with(m.Node, m.Incident)...).Scan(&state, &severity)
	switch {
	case e == sql.ErrNoRows:
		change = pendingJoined
		_, e = tx.Exec(`INSERT INTO fleet_incident_set(destination,alert_source,reporter,incident_id,incident_key,check_group,check_name,finding,node,opened,alert_severity,state,changed,grouped_by_exact_finding,alert_text) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?)`,
			set.with(m.Node, m.Incident, key, m.CheckGroup, m.Check, m.Finding, checksandalerts.AlertNode(m, hub), m.At.UnixNano(), m.AlertSeverity, FleetIncidentOpen, now.UnixNano(), alertTextColumn(m.AlertText))...)
	case e != nil:
	case state != FleetIncidentOpen:
		return nil
	case config.SeverityRank(severity) > config.SeverityRank(m.AlertSeverity):
		// The node's alert arrives after a later alert of its own
		// incident, such as its raise, that the set holds already: an
		// incident's severity only rises, so an opening, a raise, or a
		// change of exact finding below the held severity is older news,
		// and the member keeps its state.
		return nil
	default:
		_, e = tx.Exec("UPDATE fleet_incident_set SET alert_severity=?, grouped_by_exact_finding=1, alert_text=CASE WHEN ?!='' THEN ? ELSE alert_text END WHERE "+inSet+" AND reporter=? AND incident_id=?", append([]any{config.HigherSeverity(severity, m.AlertSeverity), alertTextColumn(m.AlertText), alertTextColumn(m.AlertText)}, set.with(m.Node, m.Incident)...)...)
	}
	if e != nil {
		return e
	}
	a, e := set.announcement(tx, key)
	if e != nil {
		return e
	}
	// The node's own exact_finding_changed of an exact finding that an
	// opening after a set aside named already (openNoLongerSetAside) has
	// nothing new for a destination that still holds that announcement,
	// or that has the node in a pending update. Where the opening left the
	// outbox undelivered, the announcement is gone, and it goes out.
	if m.Type == checksandalerts.ExactFindingChanged {
		var named int64
		var pending string
		if e = tx.QueryRow(`SELECT n.exact_finding_sequence_named, s.pending_change FROM fleet_node_incidents n JOIN fleet_incident_set s ON s.reporter=n.reporter AND s.incident_id=n.incident_id
 WHERE n.reporter=? AND n.incident_id=? AND s.destination=? AND s.alert_source=?`, m.Node, m.Incident, set.Destination, set.AlertSource).Scan(&named, &pending); e != nil && e != sql.ErrNoRows {
			return e
		}
		if e == nil && m.ExactFindingSequence <= named && (pending != "" || a.covers(m.AlertSeverity, m.ExactFinding)) {
			return nil
		}
	}
	if a.covers(m.AlertSeverity, m.ExactFinding) {
		return set.markPending(tx, key, m.Node, m.Incident, change, m.AlertSeverity, from, now)
	}
	if e = set.announce(tx, key, m.AlertSeverity, m.ExactFinding, remindEvery(dest), now); e != nil {
		return e
	}
	if e = set.recordSent(tx, key, m.AlertSeverity); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE fleet_incident_set SET pending_change='' WHERE "+inSet+" AND reporter=? AND incident_id=?", set.with(m.Node, m.Incident)...); e != nil {
		return e
	}
	// The key that the set, the updates, and the closing alert use, from the
	// hub's own identity, not the key that the node's alert carried.
	m.FleetIncidentKey = checksandalerts.ScopeFleetIncidentKey(checksandalerts.FleetIncidentKey(key), from.Node, from.FleetIdentity)
	return queueToDestination(tx, at, name, dest, key, m, from, key)
}

// preservePendingExactFinding keeps the exact finding on any membership row
// of the incident that still waits to be named as joined or changed in its
// key's next update, before fleet_node_incidents deletes the incident. Exact
// findings are single-line text, so the saved text follows a line break inside
// pending_change until the update runs or the row's pending change is cleared.
func preservePendingExactFinding(tx *sql.Tx, reporter, incident, exactFinding string) error {
	if exactFinding == "" {
		return nil
	}
	_, e := tx.Exec(`UPDATE fleet_incident_set SET pending_change=pending_change||char(10)||?
 WHERE reporter=? AND incident_id=? AND pending_change IN ('`+pendingJoined+`','`+pendingChanged+`')`, exactFinding, reporter, incident)
	return e
}

// groupedClosing applies an alert that closes node incidents of a grouped
// key, standing for members, to the destination's set. A member not held in
// the set goes as an ungrouped closing alert only when this destination
// recorded an ungrouped opening for that incident in incident_alert_destinations
// and no set-aside entry covers it (so a chat destination narrowed before an
// exact finding arrived still gets its recovery, while set-aside findings and
// report-closed incidents send nothing). While other incidents of the key stay
// open, the closed members are marked recovered for the key's next update;
// when the last one closes, the key's pending changes go out and then its one
// closing alert (queueClosings).
func (set IncidentSet) groupedClosing(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, message checksandalerts.Event, members []checksandalerts.Event, from QueuedBy, now time.Time) error {
	unknown, held := []checksandalerts.Event{}, []checksandalerts.Event{}
	for _, m := range members {
		var exists bool
		if e := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM fleet_incident_set WHERE "+inSet+" AND reporter=? AND incident_id=?)", set.with(m.Node, m.Incident)...).Scan(&exists); e != nil {
			return e
		}
		if exists {
			held = append(held, m)
			continue
		}
		if dest.MMHotline() != nil || from.keepsIncidents(name, dest) {
			continue
		}
		if _, covered := from.SetAsideFindings.Covering(m.CheckGroup+"/"+m.Check, m.Finding, m.ExactFinding, m.AlertSeverity); covered {
			continue
		}
		var openedHere bool
		if e := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM incident_alert_destinations WHERE incident_id=? AND destination=?)", m.Incident, name).Scan(&openedHere); e != nil {
			return e
		}
		if openedHere {
			unknown = append(unknown, m)
		}
	}
	if len(unknown) > 0 {
		if e := queueEvent(tx, at, name, dest, onlyStillOpen(message, unknown, members, from.hub())); e != nil {
			return e
		}
	}
	changed, closedBy, e := set.closeIncidents(tx, held, message.Type, now)
	if e != nil || len(changed) == 0 {
		return e
	}
	for _, key := range checksandalerts.Names(changed) {
		open, e := set.hasOpen(tx, key, "")
		if e != nil {
			return e
		}
		for _, m := range closedBy[key] {
			// Only a recovery is ok again; a retirement is no news for the
			// update while the key stays open, as in every fleet incident set.
			if open && message.Type != "closed_without_recovery" {
				if e = set.markPending(tx, key, m.Node, m.Incident, pendingRecovered, m.AlertSeverity, from, now); e != nil {
					return e
				}
			}
		}
	}
	if from.AwaitingFirstReports {
		return nil
	}
	waiting, e := waitingFailureKeys(tx, from.hub(), members)
	if e != nil {
		return e
	}
	closings, e := set.closeKeys(tx, changed, waiting, dest.MMHotline() != nil, false, now)
	if e != nil {
		return e
	}
	return set.queueClosings(tx, at, name, dest, closings, closedBy, message, from, now)
}

// queueClosings queues each key's closing alert for the destination name
// after the key's pending changes (queueUpdate): first the update, then the
// closing alert, in one transaction. The mmhotline destination gets
// MMHotline's resolution, or its resolved-sos while the key stays open below
// sos, which leaves the pending changes for the update. closedBy are the
// alerts whose incidents closed now, and cause the message that closed
// the keys, when an alert did.
func (set IncidentSet) queueClosings(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, closings []keyClosing, closedBy map[string][]checksandalerts.Event, cause checksandalerts.Event, from QueuedBy, now time.Time) error {
	for _, c := range closings {
		if c.stillOpen == nil {
			addedSeverity, e := set.queueUpdate(tx, at, name, dest, c.key, true, c.announced, from, now)
			if e != nil {
				return e
			}
			if addedSeverity != "" {
				c.sent = lowestFirst(append(slices.Clone(c.sent), addedSeverity))
			}
		}
		var e error
		if dest.MMHotline() != nil {
			step := closesKey
			if c.stillOpen != nil {
				step = resolvesSos
			}
			e = set.queueMMHotlineAlerts(tx, at, name, dest, c.key, []checksandalerts.Event{c.mmhotlineAlert(cause, from, now)}, step)
		} else {
			e = queueEvent(tx, at, name, dest, c.closingAlert(closedBy[c.key], cause, from, now))
		}
		if e != nil {
			return e
		}
	}
	return nil
}

// pendingNode is a membership row with a pending change, for an update.
type pendingNode struct {
	reporter, incident, node, change, severity, exactFinding string
	marked                                                   int64
}

// pendingChangesOfKey reads the membership rows of one key of a set that
// have a pending change, for each update and closing of the key.
const pendingChangesOfKey = `SELECT s.reporter, s.incident_id, s.node, s.pending_change, s.alert_severity, s.changed, s.check_group, s.check_name, s.finding, COALESCE(n.exact_finding,''), CASE WHEN s.alert_text!='' THEN s.alert_text ELSE COALESCE(n.alert_text,'') END FROM fleet_incident_set s
 LEFT JOIN fleet_node_incidents n ON n.reporter=s.reporter AND n.incident_id=s.incident_id
 WHERE s.destination=? AND s.alert_source=? AND s.incident_key=? AND s.pending_change!='' ORDER BY s.node`

// queueUpdate queues the key's due pending changes for the destination name
// as one finding_nodes_changed update, and clears them. Nodes that joined
// or changed at sos are due at once; every other change is due once a
// shared tick has passed since it was marked, so a warn node never rides in
// an sos update. The update's severity is the highest among the nodes that
// it adds or changes, and info when it only names nodes that are ok again.
// When the key closes (closing), every change is due, and an update of
// recovered nodes alone is left out: the closing alert names them.
func (set IncidentSet) queueUpdate(tx *sql.Tx, at int64, name string, dest checksandalerts.Destination, key string, closing bool, announced []string, from QueuedBy, now time.Time) (string, error) {
	rows, e := tx.Query(pendingChangesOfKey, set.with(key)...)
	if e != nil {
		return "", e
	}
	every := from.newlyAffectedNodesEvery()
	lastTick := now.UnixNano() / int64(every) * int64(every)
	pending, waiting := []pendingNode{}, false
	var about checksandalerts.Event
	for rows.Next() {
		var p pendingNode
		var group, check, finding, alertTextRaw string
		if e = rows.Scan(&p.reporter, &p.incident, &p.node, &p.change, &p.severity, &p.marked, &group, &check, &finding, &p.exactFinding, &alertTextRaw); e != nil {
			_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
			return "", e
		}
		if change, saved, ok := strings.Cut(p.change, "\n"); ok {
			p.change = change
			if p.exactFinding == "" {
				p.exactFinding = saved
			}
		}
		if !closing && p.marked >= lastTick && (p.change == pendingRecovered || p.severity != "sos") {
			waiting = true
			continue
		}
		alertText := about.AlertText
		if parsed := parseAlertTextColumn(alertTextRaw); parsed != nil {
			alertText = parsed
		}
		about = checksandalerts.Event{CheckGroup: group, Check: check, Finding: finding, AlertText: alertText}
		pending = append(pending, p)
	}
	_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
	if e = rows.Err(); e != nil {
		return "", e
	}
	named, recoveredReporters := pending[:0:0], map[string]bool{}
	for _, p := range pending {
		if _, e = tx.Exec("UPDATE fleet_incident_set SET pending_change='' WHERE "+inSet+" AND reporter=? AND incident_id=?", set.with(p.reporter, p.incident)...); e != nil {
			return "", e
		}
		// The node's current open membership of the key decides what the
		// update says of it: a node whose incident recovered and that
		// failed again in a later incident of the key is affected, never
		// ok again. A node with several recovered incidents of the key,
		// such as one that recovered, failed again, and recovered again
		// before the tick, is one node ok again.
		if p.change == pendingRecovered {
			if recoveredReporters[p.reporter] {
				continue
			}
			recoveredReporters[p.reporter] = true
			var failingAgain bool
			if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM fleet_incident_set WHERE "+inSet+" AND incident_key=? AND reporter=? AND state=?)", set.with(key, p.reporter, FleetIncidentOpen)...).Scan(&failingAgain); e != nil {
				return "", e
			}
			if failingAgain {
				continue
			}
		}
		named = append(named, p)
	}
	pending = named
	nextDue := int64(0)
	if waiting {
		nextDue = nextSharedTick(now, every).UnixNano()
	}
	if _, e = tx.Exec("UPDATE fleet_incident_keys SET next_update_due=? WHERE "+inSet+" AND incident_key=?", append([]any{nextDue}, set.with(key)...)...); e != nil {
		return "", e
	}
	added := slices.ContainsFunc(pending, func(p pendingNode) bool { return p.change != pendingRecovered })
	if len(pending) == 0 || closing && !added {
		return "", nil
	}
	if !closing {
		a, e := set.announcement(tx, key)
		if e != nil {
			return "", e
		}
		announced = a.exactFindings
	}
	update := findingNodesUpdate(key, about, pending, announced, from, now)
	addedSeverity := ""
	if added {
		addedSeverity = update.AlertSeverity
		if !closing {
			if e = set.recordSent(tx, key, update.AlertSeverity); e != nil {
				return "", e
			}
		}
	}
	return addedSeverity, queueToDestination(tx, at, name, dest, key, update, from, "")
}

// findingNodesUpdate is the finding_nodes_changed update of the key about,
// for the pending nodes. It names up to CombinedNames nodes of each exact
// finding, the exact findings not announced before first, and the nodes
// that are ok again, and counts the rest. Its at is the time it is sent.
func findingNodesUpdate(key string, about checksandalerts.Event, pending []pendingNode, announced []string, from QueuedBy, now time.Time) checksandalerts.Event {
	e := checksandalerts.Event{ID: incidents.ID(), Type: checksandalerts.FindingNodesChanged, Node: from.Node, CheckGroup: about.CheckGroup, Check: about.Check, Finding: about.Finding, At: now,
		FleetIncidentKey: checksandalerts.ScopeFleetIncidentKey(checksandalerts.FleetIncidentKey(key), from.Node, from.FleetIdentity)}
	byExactFinding := map[string]*checksandalerts.ExactFindingNodes{}
	groups := []*checksandalerts.ExactFindingNodes{}
	recovered := []string{}
	for _, p := range pending {
		if p.change == pendingRecovered {
			recovered = append(recovered, p.node)
			continue
		}
		e.AlertSeverity = config.HigherSeverity(e.AlertSeverity, p.severity)
		group := byExactFinding[p.exactFinding]
		if group == nil {
			group = &checksandalerts.ExactFindingNodes{ExactFinding: p.exactFinding, Nodes: []string{}}
			byExactFinding[p.exactFinding] = group
			groups = append(groups, group)
		}
		if len(group.Nodes) < CombinedNames {
			group.Nodes = append(group.Nodes, p.node)
		}
		group.NodeCount++
		if len(e.Nodes) < CombinedNames {
			e.Nodes = append(e.Nodes, p.node)
		}
		e.NodeCount++
	}
	if e.AlertSeverity == "" {
		e.AlertSeverity = "info"
	}
	// The exact findings that were not announced before come first; within
	// each part, the exact findings are in the order of their text.
	slices.SortFunc(groups, func(a, b *checksandalerts.ExactFindingNodes) int {
		return strings.Compare(a.ExactFinding, b.ExactFinding)
	})
	slices.SortStableFunc(groups, func(a, b *checksandalerts.ExactFindingNodes) int {
		return boolRank(slices.Contains(announced, a.ExactFinding)) - boolRank(slices.Contains(announced, b.ExactFinding))
	})
	e.RecoveredNodeCount = len(recovered)
	e.RecoveredNodes = recovered[:min(len(recovered), CombinedNames)]
	nameNodes := func(nodes []string, count int) string {
		names := strings.Join(nodes, ", ")
		if more := count - len(nodes); more > 0 {
			names += fmt.Sprintf(", and %d more", more)
		}
		return names
	}
	nodes := func(n int) string {
		if n == 1 {
			return "1 node"
		}
		return fmt.Sprintf("%d nodes", n)
	}
	parts := []string{}
	if e.NodeCount > 0 {
		parts = append(parts, nodes(e.NodeCount)+" added")
	}
	if e.RecoveredNodeCount > 0 {
		parts = append(parts, nodes(e.RecoveredNodeCount)+" ok again")
	}
	titleParts := append(checksandalerts.SubjectTitleParts(about), checksandalerts.WordsTitlePart(": "+strings.Join(parts, ", ")))
	title := checksandalerts.TitleText(titleParts)
	e.Title, e.TitleWasShortened = checksandalerts.FitTitle(titleParts)
	e.WriteTitleWithAlertSeverity()
	e.Message = title
	// The lines after the exact findings always fit: the nodes that are ok
	// again, with up to CombinedNames names, and the command that lists
	// every node. The exact findings take what is left, less a reserve for
	// the line that counts those that do not fit and for the line that
	// MMHotline's alert adds (QueuedBy.SentBy).
	last := []string{}
	if e.RecoveredNodeCount > 0 {
		last = append(last, "ok again on "+nodes(e.RecoveredNodeCount)+": "+nameNodes(e.RecoveredNodes, e.RecoveredNodeCount))
	}
	listAll := "mmwatchdog fleet findings " + about.CheckGroup + "/" + about.Check
	if about.Finding != "" {
		listAll += " --finding '" + strings.ReplaceAll(about.Finding, "'", `'\''`) + "'"
	}
	last = append(last, "List every node on the MMWatchdog fleet hub: "+listAll)
	lines := []string{title}
	listed, budget := 0, UpdateMessageLimit-len(title)-len(strings.Join(last, "\n"))-512
	for _, group := range groups {
		exactFinding := group.ExactFinding
		block := exactFinding + "\n  on " + nodes(group.NodeCount) + ": " + nameNodes(group.Nodes, group.NodeCount)
		if !slices.Contains(announced, exactFinding) {
			block = "new: " + block
		}
		if budget -= len(block) + 1; budget < 0 {
			break
		}
		lines = append(lines, block)
		e.NodesByExactFinding = append(e.NodesByExactFinding, *group)
		listed++
	}
	if more := len(groups) - listed; more > 0 {
		count := 0
		for _, group := range groups[listed:] {
			count += group.NodeCount
		}
		lines = append(lines, fmt.Sprintf("and %d more exact findings on %s", more, nodes(count)))
	}
	e.Body = strings.Join(append(lines, last...), "\n")
	return e
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// dueKeys reads the keys whose update or reminder, by column, is due, on
// each delivery step (fleet_incident_keys_update, fleet_incident_keys_reminder).
func dueKeys(column string) string {
	return "SELECT destination, alert_source, incident_key FROM fleet_incident_keys WHERE " + column + ">0 AND " + column + "<=?"
}

// SendDueUpdatesAndReminders is the hub's step for grouped keys on the
// delivery worker's tick: each key whose update is due sends its pending
// changes to the destination, and each key whose reminder is due sends one
// reminder, while one of its members is eligible. destinations are the
// destinations in force.
func (s *Store) SendDueUpdatesAndReminders(destinations map[string]checksandalerts.Destination, now time.Time) error {
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	from := QueuedBy{Role: FleetHubSender, Node: s.Node, FleetIdentity: s.FleetIdentity, NewlyAffectedNodesEvery: s.newlyAffectedNodesEvery()}
	for _, due := range []struct {
		column string
		send   func(set IncidentSet, name string, dest checksandalerts.Destination, key string) error
	}{
		{"next_update_due", func(set IncidentSet, name string, dest checksandalerts.Destination, key string) error {
			_, e := set.queueUpdate(tx, now.UnixNano(), name, dest, key, false, nil, from, now)
			return e
		}},
		{"next_reminder_due", func(set IncidentSet, name string, dest checksandalerts.Destination, key string) error {
			return set.remind(tx, name, dest, destinations, key, from, now)
		}},
	} {
		rows, e := tx.Query(dueKeys(due.column), now.UnixNano())
		if e != nil {
			return e
		}
		type dueKey struct {
			set IncidentSet
			key string
		}
		keys := []dueKey{}
		for rows.Next() {
			var k dueKey
			if e = rows.Scan(&k.set.Destination, &k.set.AlertSource, &k.key); e != nil {
				_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
				return e
			}
			keys = append(keys, k)
		}
		_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
		if e = rows.Err(); e != nil {
			return e
		}
		for _, k := range keys {
			dest, configured := destinations[k.set.Destination]
			if current, _ := IncidentSetOf(k.set.Destination, dest); !configured || current != k.set {
				// The set of a destination that is gone; the next commit
				// deletes it (keepOnlyIncidentSets).
				if _, e = tx.Exec("UPDATE fleet_incident_keys SET "+due.column+"=0 WHERE "+inSet+" AND incident_key=?", k.set.with(k.key)...); e != nil {
					return e
				}
				continue
			}
			if e = due.send(k.set, k.set.Destination, dest, k.key); e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}

// scheduleGroupedReminders keeps fleet_incident_keys.next_reminder_due aligned
// with each destination's current remind_every on start and reload: enabling
// reminders starts the schedule for already-announced open grouped keys, and
// disabling them clears it.
func scheduleGroupedReminders(tx *sql.Tx, destinations map[string]checksandalerts.Destination, now time.Time) error {
	for _, name := range checksandalerts.Names(destinations) {
		dest := destinations[name]
		set, _ := IncidentSetOf(name, dest)
		every := remindEvery(dest)
		if every <= 0 {
			if _, e := tx.Exec("UPDATE fleet_incident_keys SET next_reminder_due=0 WHERE "+inSet+" AND next_reminder_due!=0", set.with()...); e != nil {
				return e
			}
			continue
		}
		due := now.Add(every).UnixNano()
		if _, e := tx.Exec(`UPDATE fleet_incident_keys SET next_reminder_due=?
 WHERE `+inSet+` AND (next_reminder_due=0 OR next_reminder_due>?) AND announced_alert_severity!=''
 AND EXISTS (SELECT 1 FROM fleet_incident_set s
  WHERE s.destination=fleet_incident_keys.destination AND s.alert_source=fleet_incident_keys.alert_source
   AND s.incident_key=fleet_incident_keys.incident_key AND s.state=? AND s.grouped_by_exact_finding=1)`,
			append([]any{due}, set.with(due, FleetIncidentOpen)...)...); e != nil {
			return e
		}
	}
	return nil
}

// remind queues the hub's one reminder for the destination name and the
// key, while at least one member is eligible: open in the set, grouped by
// exact finding (a member without an exact finding keeps its node's own
// reminders, which intake lets through: hubRemindsOf), eligible on its node (reminder_eligible: neither in maintenance nor in quiet time),
// and still routed to the destination at its current severity and routing
// filter. The next reminder is due remind_every later; without an eligible
// member, the hub looks again a minute later.
func (set IncidentSet) remind(tx *sql.Tx, name string, dest checksandalerts.Destination, destinations map[string]checksandalerts.Destination, key string, from QueuedBy, now time.Time) error {
	every := remindEvery(dest)
	if every <= 0 {
		_, e := tx.Exec("UPDATE fleet_incident_keys SET next_reminder_due=0 WHERE "+inSet+" AND incident_key=?", set.with(key)...)
		return e
	}
	rows, e := tx.Query(`SELECT s.node, s.alert_severity, s.check_group, s.check_name, s.finding, n.opened, n.send_alerts_only_to_destinations, CASE WHEN s.alert_text!='' THEN s.alert_text ELSE n.alert_text END FROM fleet_incident_set s
 JOIN fleet_node_incidents n ON n.reporter=s.reporter AND n.incident_id=s.incident_id
 WHERE s.destination=? AND s.alert_source=? AND s.incident_key=? AND s.state=? AND s.grouped_by_exact_finding=1 AND n.reminder_eligible=1 AND n.set_aside_entry='' AND n.alert_severity=s.alert_severity ORDER BY s.node`, set.with(key, FleetIncidentOpen)...)
	if e != nil {
		return e
	}
	reminder := checksandalerts.Event{Type: "reminder", Destination: name, Node: from.Node}
	var opened int64
	for rows.Next() {
		var node, severity, group, check, finding, onlyToRaw, alertTextRaw string
		var since int64
		if e = rows.Scan(&node, &severity, &group, &check, &finding, &since, &onlyToRaw, &alertTextRaw); e != nil {
			_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
			return e
		}
		var onlyTo *[]string
		if onlyToRaw != "" {
			onlyTo = &[]string{}
			if e = json.Unmarshal([]byte(onlyToRaw), onlyTo); e != nil {
				_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
				return e
			}
		}
		if !config.GoesTo(name, dest, checksandalerts.Event{Type: "reminder", AlertSeverity: severity, SendAlertsOnlyToDestinations: onlyTo}, destinations) {
			continue
		}
		reminder.CheckGroup, reminder.Check, reminder.Finding = group, check, finding
		if reminder.AlertText == nil {
			reminder.AlertText = parseAlertTextColumn(alertTextRaw)
		}
		reminder.AlertSeverity = config.HigherSeverity(reminder.AlertSeverity, severity)
		if len(reminder.Nodes) < CombinedNames {
			reminder.Nodes = append(reminder.Nodes, node)
		}
		reminder.NodeCount++
		if opened == 0 || since < opened {
			opened = since
		}
	}
	_ = rows.Close() // This cursor only reads data; scan and iteration errors already determine the result.
	if e = rows.Err(); e != nil {
		return e
	}
	next := now.Add(every)
	if reminder.NodeCount > 0 {
		reminder.ID, reminder.At = incidents.ID(), now
		reminder.FleetIncidentKey = checksandalerts.ScopeFleetIncidentKey(checksandalerts.FleetIncidentKey(key), from.Node, from.FleetIdentity)
		names := strings.Join(reminder.Nodes, ", ")
		if more := reminder.NodeCount - len(reminder.Nodes); more > 0 {
			names += fmt.Sprintf(", and %d more", more)
		}
		reminder.Message = fmt.Sprintf("%s still failing on %d nodes since %s: %s", reminder.DisplayCheck(), reminder.NodeCount, checksandalerts.ClockTime(time.Unix(0, opened), now), names)
		if reminder.NodeCount == 1 {
			reminder.Node, reminder.Nodes, reminder.NodeCount = reminder.Nodes[0], nil, 0 //nolint:nilaway // NodeCount 1 means the loop appended exactly one node to Nodes.
			reminder.Message = fmt.Sprintf("%s still failing since %s", reminder.DisplayCheck(), checksandalerts.ClockTime(time.Unix(0, opened), now))
		}
		reminder.WriteAlertTexts([]checksandalerts.Event{reminder}, from.hub())
		if e = queueToDestination(tx, now.UnixNano(), name, dest, key, reminder, from, ""); e != nil {
			return e
		}
	} else {
		next = now.Add(time.Minute)
	}
	_, e = tx.Exec("UPDATE fleet_incident_keys SET next_reminder_due=? WHERE "+inSet+" AND incident_key=?", append([]any{next.UnixNano()}, set.with(key)...)...)
	return e
}
