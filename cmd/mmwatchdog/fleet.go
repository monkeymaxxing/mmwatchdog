package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"mmwatchdog/internal/checksandalerts"
	"mmwatchdog/internal/fleet"
)

const defaultNodeEventsLimit = 15

// printFleet compresses healthy nodes to a count and expands the rest. It
// exits with the worst node's code. The view of one node group shows the
// nodes of that node group and leaves out what is about the whole fleet: the
// hub-outage alerter nodes and the refused joins.
func printFleet(b []byte, asJSON bool, now time.Time) error {
	return printFleetStyled(b, asJSON, now, stdoutStyle())
}

func printFleetStyled(b []byte, asJSON bool, now time.Time, st termStyle) error {
	var f fleet.Fleet
	if e := json.Unmarshal(b, &f); e != nil {
		return e
	}
	if asJSON {
		if e := printJSON(f); e != nil {
			return e
		}
	} else {
		f = cleaned(f)
		healthy := 0
		unhealthy := []fleet.FleetNode{}
		for _, s := range f.Nodes {
			if isHealthy(s, now) {
				healthy++
			} else {
				unhealthy = append(unhealthy, s)
			}
		}
		if f.NodeGroup != "" {
			fmt.Printf("Node group %s of the fleet at %s: %s, %d healthy\n", f.NodeGroup, f.Address, countOf(len(f.Nodes), "node"), healthy)
		} else {
			fmt.Printf("Fleet at %s: %s, %d healthy\n", f.Address, countOf(len(f.Nodes), "node"), healthy)
		}
		if len(unhealthy) > 0 {
			names := make([]string, len(unhealthy))
			states := make([]string, len(unhealthy))
			healths := make([]string, len(unhealthy))
			for i, s := range unhealthy {
				names[i] = s.Name
				states[i] = s.State
				healths[i] = exitCodeLabel(s.ExitCode)
			}
			nameWidth := cappedColumnWidth(names, maxNodeColumnWidth)
			stateWidth := cappedColumnWidth(states, 0)
			healthWidth := cappedColumnWidth(healths, 0)
			for _, s := range unhealthy {
				fmt.Println()
				printNodeLine(s, now, nameWidth, stateWidth, healthWidth, st)
			}
		}
		footer := []string{}
		if f.SetAsideFindingCount > 0 {
			footer = append(footer, fmt.Sprintf("Set aside: %s on %s", countOf(f.SetAsideFindingCount, "finding"), countOf(f.NodesWithSetAsideFindings, "node")))
		}
		if f.NodeGroup == "" {
			outageAlerters := []string{}
			for _, s := range f.Nodes {
				if s.OutageAlerter {
					outageAlerters = append(outageAlerters, s.Name+outageAlerterPreference(s))
				}
			}
			if len(outageAlerters) == 0 {
				outageAlerters = append(outageAlerters, "none; no other node reports")
			}
			footer = append(footer, "Hub-outage alerter nodes: "+strings.Join(outageAlerters, ", "))
		}
		for _, s := range f.Nodes {
			if s.NodeStatusReport != nil {
				for _, n := range checksandalerts.Names(s.NodeStatusReport.Maintenance) {
					footer = append(footer, fmt.Sprintf("Maintenance: %s %s %s", s.Name, n, s.NodeStatusReport.Maintenance[n].Describe()))
				}
			}
		}
		// How far back the hub's measurement history of nodes reaches is a
		// fact about the whole fleet too, and no storage problem.
		if sentence := f.MeasurementHistoryOfNodes.CutShortSentence(now); sentence != "" && f.NodeGroup == "" {
			footer = append(footer, sentence)
		}
		if r := f.RefusedJoins; r.Count > 0 && f.NodeGroup == "" {
			footer = append(footer, fmt.Sprintf("Refused joins: %d with a wrong join code, latest from %s at %s", r.Count, r.Address, r.Last.Format(time.RFC3339)))
		}
		if f.StorageError != "" {
			footer = append(footer, st.red("Storage:")+" "+f.StorageError)
		}
		if len(footer) > 0 && len(unhealthy) > 0 {
			fmt.Println()
		}
		for _, line := range footer {
			fmt.Println(line)
		}
	}
	if f.ExitCode != 0 {
		return exitStatus(f.ExitCode)
	}
	return nil
}

func outageAlerterPreference(s fleet.FleetNode) string {
	if s.PreferOutageAlerter {
		return " (preferred)"
	}
	return ""
}

// isHealthy reports a node that needs no attention: reporting, healthy by
// its own summary, with a sound clock and no recent claim on its name.
func isHealthy(s fleet.FleetNode, now time.Time) bool {
	return s.State == "reporting" && s.ExitCode == 0 && s.ClockOffset == 0 && !recentConflict(s, now) && (s.NodeStatusReport == nil || len(s.NodeStatusReport.Delivery.FailingDestinations) == 0)
}
func recentConflict(s fleet.FleetNode, now time.Time) bool {
	return s.Conflict != nil && now.Sub(s.Conflict.At) < time.Hour
}

// printNodeLine prints an expanded node and what needs attention on it. A
// silent node's details are its last known state.
func printNodeLine(s fleet.FleetNode, now time.Time, nameWidth, stateWidth, healthWidth int, st termStyle) {
	health := exitCodeLabel(s.ExitCode)
	line := padColumn(s.Name, nameWidth) + "  " + st.paddedState(s.State, stateWidth) + "  " + st.paddedState(health, healthWidth)
	if s.NodeStatusReport != nil && s.State != "silent" {
		if res := nodeResourceLine(s.NodeStatusReport.NodeResources); res != "" {
			line += "  " + res
		}
	}
	fmt.Println(line + "  " + contact(s, now))
	if len(s.NodeGroups) > 0 {
		fmt.Println("  Node groups:", strings.Join(s.NodeGroups, ", "))
	}
	if s.ClockOffset != 0 {
		fmt.Printf("  Clock offset: %s\n", s.ClockOffset.Round(time.Second))
	}
	if recentConflict(s, now) {
		fmt.Printf("  Name conflict: a node at %s claimed this name at %s\n", s.Conflict.Address, s.Conflict.At.Format(time.RFC3339))
	}
	if s.NodeStatusReport == nil {
		return
	}
	prefix := "  "
	if s.State == "silent" {
		prefix = "  last known: "
	}
	for _, a := range s.NodeStatusReport.Summary.Attention {
		// An entry about one failed systemd unit names the unit after its check.
		about := a.Check
		if a.Finding != "" {
			about += ": " + a.Finding
		}
		// A check that has not run yet has no time to show.
		since := ""
		if !a.Since.IsZero() {
			since = " since " + a.Since.Format(time.RFC3339)
		}
		fmt.Printf("%s%s %s%s: %s\n", prefix, about, st.state(a.State), since, a.Message)
	}
	for _, failing := range s.NodeStatusReport.Delivery.FailingDestinations {
		fmt.Println(prefix + failing.Describe())
	}
	if s.NodeStatusReport.StorageError != "" {
		fmt.Printf("%sstorage: %s\n", prefix, s.NodeStatusReport.StorageError)
	}
}

// contact describes the last report, or the join when there is none.
func contact(s fleet.FleetNode, now time.Time) string {
	if s.LastReport.IsZero() {
		return "no report since joining at " + s.Joined.Format(time.RFC3339)
	}
	return fmt.Sprintf("last report %s (%s ago)", s.LastReport.Format(time.RFC3339), now.Sub(s.LastReport).Round(time.Second))
}

func nodeResourceLine(node map[string]checksandalerts.Measurement) string {
	parts := []string{}
	for _, n := range []string{"cpu", "memory", "disk"} {
		if m, ok := node[n]; ok {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", n, m.Value))
		}
	}
	return strings.Join(parts, "  ")
}

// printNode shows one node's overview, checks, incidents with evidence, and
// recent events. It exits with that node's code.
func printNode(b []byte, asJSON bool, now time.Time) error {
	return printNodeStyled(b, asJSON, false, now, stdoutStyle())
}

func printNodeStyled(b []byte, asJSON, allEvents bool, now time.Time, st termStyle) error {
	var s fleet.FleetNode
	if e := json.Unmarshal(b, &s); e != nil {
		return e
	}
	if asJSON {
		if e := printJSON(s); e != nil {
			return e
		}
	} else {
		s = cleaned(s)
		fmt.Printf("%s: %s, %s\n", st.bold(s.Name), st.state(s.State), st.state(exitCodeLabel(s.ExitCode)))
		if s.StorageError != "" {
			fmt.Println(st.red("Storage:"), s.StorageError)
		}
		fmt.Println()
		fmt.Println(st.bold("Overview"))
		fmt.Println("  Contact:", contact(s, now))
		joined := "  Joined: " + s.Joined.Format(time.RFC3339)
		if s.Address != "" {
			joined += " from " + s.Address
		}
		fmt.Println(joined)
		if len(s.NodeGroups) > 0 {
			fmt.Println("  Node groups:", strings.Join(s.NodeGroups, ", "))
		} else {
			fmt.Println("  Node groups: none")
		}
		if !s.Replaced.IsZero() {
			fmt.Println("  Replaced a silent node of the same name at", s.Replaced.Format(time.RFC3339))
		}
		if s.OutageAlerter {
			fmt.Println("  Watches the hub" + outageAlerterPreference(s))
		} else if s.PreferOutageAlerter {
			fmt.Println("  Prefers to watch the hub; another preferred node has the role")
		}
		if s.ClockOffset != 0 {
			fmt.Printf("  Clock offset: %s\n", s.ClockOffset.Round(time.Second))
		}
		if s.Conflict != nil {
			fmt.Printf("  Name conflict: a node at %s claimed this name at %s\n", s.Conflict.Address, s.Conflict.At.Format(time.RFC3339))
		}
		if r := s.NodeStatusReport; r != nil {
			fmt.Printf("  Build: mmwatchdog %s (%s, %s/%s); configuration %.12s\n", r.Build.Version, shortRevision(r.Build.Revision), r.Build.OS, r.Build.Arch, r.Config)
			if res := nodeResourceLine(r.NodeResources); res != "" {
				fmt.Println("  Node resources:", res)
			}
			fmt.Println("  " + r.Delivery.Describe())
			// The latest error is printed on its own only when no failing
			// destination shows it: it can be the mmhotline destination's.
			lastErrorShown := r.Delivery.LastError == ""
			for _, failing := range r.Delivery.FailingDestinations {
				fmt.Println("  " + failing.Describe())
				lastErrorShown = lastErrorShown || failing.ShowsError(r.Delivery.LastError)
			}
			if !lastErrorShown {
				fmt.Println("  Last delivery error:", r.Delivery.LastError)
			}
			if r.StorageError != "" {
				fmt.Println("  Storage:", r.StorageError)
			}
			for _, n := range checksandalerts.Names(r.Maintenance) {
				fmt.Printf("  Maintenance: %s %s\n", n, r.Maintenance[n].Describe())
			}
			if len(r.Checks) > 0 {
				fmt.Println()
				fmt.Println(st.bold("Checks"))
				checkNames := checksandalerts.Names(r.Checks)
				sortCheckKeys(checkNames, func(k string) string { return r.Checks[k].State })
				nameItems := make([]string, 0, len(checkNames))
				stateItems := make([]string, 0, len(checkNames))
				for _, key := range checkNames {
					c := r.Checks[key]
					nameItems = append(nameItems, key)
					stateItems = append(stateItems, c.State)
					for _, unit := range checksandalerts.Names(c.Findings) {
						nameItems = append(nameItems, "  "+unit)
						stateItems = append(stateItems, c.Findings[unit].State)
					}
				}
				nameWidth := cappedColumnWidth(nameItems, maxNameColumnWidth)
				stateWidth := cappedColumnWidth(stateItems, 0)
				inHealthySection := false
				prevExpanded := false
				for i, key := range checkNames {
					c := r.Checks[key]
					hasDetails := len(c.Findings) > 0 || c.FailureIncident != nil || c.CannotCheckIncident != nil
					if i > 0 {
						if !inHealthySection && c.State == "ok" && r.Checks[checkNames[i-1]].State != "ok" {
							fmt.Println()
							inHealthySection = true
						} else if prevExpanded || hasDetails {
							fmt.Println()
						}
					}
					if c.State == "ok" {
						inHealthySection = true
					}
					line := padColumn(key, nameWidth) + "  " + st.paddedState(c.State, stateWidth)
					if c.Message != "" {
						line += "  " + c.Message
					}
					fmt.Println(strings.TrimRight(line, " "))
					// An every_systemd_unit check has one line for each failed unit.
					for _, unit := range checksandalerts.Names(c.Findings) {
						u := c.Findings[unit]
						message := u.Message
						for _, a := range s.SetAsideFindings {
							if a.Check == key && a.Finding == unit {
								message = "set aside (" + a.Reason + ") until the exact finding changes"
							}
						}
						unitLine := padColumn("  "+unit, nameWidth) + "  " + st.paddedState(u.State, stateWidth)
						if message != "" {
							unitLine += "  " + message
						}
						fmt.Println(strings.TrimRight(unitLine, " "))
					}
					if c.FailureIncident != nil {
						fmt.Println("  Failure evidence:")
						printEvidence(c.FailureIncident.Evidence)
					}
					if c.CannotCheckIncident != nil {
						fmt.Println("  Cannot-check evidence:")
						printEvidence(c.CannotCheckIncident.Evidence)
					}
					for _, unit := range checksandalerts.Names(c.Findings) {
						if t := c.Findings[unit].FailureIncident; t != nil {
							fmt.Printf("  Open failure incident of %s, alert severity %s:\n", unit, t.AlertSeverity)
							printEvidence(t.Evidence)
						}
					}
					prevExpanded = hasDetails
				}
			}
		}
		if len(s.Events) > 0 {
			fmt.Println()
			fmt.Println(st.bold("Recent events"))
			shown := s.Events
			truncated := !allEvents && len(shown) > defaultNodeEventsLimit
			if truncated {
				shown = shown[:defaultNodeEventsLimit]
			}
			printEvents(shown, false, st)
			if truncated {
				fmt.Printf("Showing %d of %d events; use --last or --since to see more.\n", len(shown), len(s.Events))
			}
		}
	}
	if s.ExitCode != 0 {
		return exitStatus(s.ExitCode)
	}
	return nil
}

// printFindings shows every node with a finding of one check: each finding,
// then each exact finding with the nodes that have it.
func printFindings(b []byte, asJSON bool) error {
	return printFindingsStyled(b, asJSON, stdoutStyle())
}

func printFindingsStyled(b []byte, asJSON bool, st termStyle) error {
	var found fleet.FindingsOfCheck
	if e := json.Unmarshal(b, &found); e != nil {
		return e
	}
	if asJSON {
		return printJSON(found)
	}
	found = cleaned(found)
	nodes := map[string]bool{}
	var nodeNames, states, severities []string
	for _, f := range found.Findings {
		for _, n := range f.Nodes {
			nodes[n.Node] = true
			nodeNames = append(nodeNames, n.Node)
			states = append(states, n.State)
			severities = append(severities, n.AlertSeverity)
		}
	}
	nodeWidth := cappedColumnWidth(nodeNames, maxNodeColumnWidth)
	stateWidth := cappedColumnWidth(states, 0)
	sevWidth := cappedColumnWidth(severities, 0)
	fmt.Printf("%s: %s on %s\n", found.Check, countOf(len(found.Findings), "finding"), countOf(len(nodes), "node"))
	for _, f := range found.Findings {
		fmt.Println()
		fmt.Println(st.bold(f.Finding))
		for i, n := range f.Nodes {
			if i == 0 || n.ExactFinding != f.Nodes[i-1].ExactFinding {
				exact, count := n.ExactFinding, 0
				for _, other := range f.Nodes[i:] {
					if other.ExactFinding == exact {
						count++
					}
				}
				if exact == "" {
					exact = "no exact finding"
				}
				fmt.Printf("  %s: %s\n", exact, countOf(count, "node"))
			}
			line := "    " + padColumn(n.Node, nodeWidth) + "  " + st.paddedState(n.State, stateWidth) + "  " + st.paddedSeverity(n.AlertSeverity, sevWidth)
			if !n.FailingSince.IsZero() {
				line += "  failing since " + n.FailingSince.Format(time.RFC3339)
			}
			if n.NodeState != "reporting" {
				line += "  (node " + st.state(n.NodeState) + ")"
			}
			if n.SetAside {
				line += "  set aside (" + n.SetAsideReason + ")"
			}
			fmt.Println(strings.TrimRight(line, " "))
		}
	}
	return nil
}

// printSetAsideFindings shows each set-aside entry in force, with what it
// covers now.
func printSetAsideFindings(b []byte, asJSON bool) error {
	return printSetAsideFindingsStyled(b, asJSON, stdoutStyle())
}

func printSetAsideFindingsStyled(b []byte, asJSON bool, st termStyle) error {
	var listing struct {
		SetAsideFindings []fleet.SetAsideFindingNow `json:"set_aside_findings"`
	}
	if e := json.Unmarshal(b, &listing); e != nil {
		return e
	}
	if asJSON {
		return printJSON(listing)
	}
	listing = cleaned(listing)
	if len(listing.SetAsideFindings) == 0 {
		fmt.Println("No finding is set aside: the hub has no entry in /etc/mmwatchdog/set_aside_findings.yml.")
		return nil
	}
	for i, e := range listing.SetAsideFindings {
		if i > 0 {
			fmt.Println()
		}
		fmt.Println(st.bold(e.Check + ": " + e.Finding))
		fmt.Println("  Exact finding:", e.ExactFinding)
		fmt.Println("  Reason:", e.Reason)
		fmt.Println("  Investigation note:", e.InvestigationNote)
		fmt.Printf("  Set aside by %s on %s\n", e.SetAsideBy, e.SetAsideOn)
		var status string
		if e.MatchesNoNodeNow {
			status = st.state("stale") + " — matches no node now"
		} else {
			covers := "covers " + countOf(e.CoveredNodeCount, "node")
			if len(e.CoveredNodes) > 0 {
				nodeList := strings.Join(e.CoveredNodes, ", ")
				if more := e.CoveredNodeCount - len(e.CoveredNodes); more > 0 {
					nodeList += fmt.Sprintf(", and %d more", more)
				}
				covers += " (" + nodeList + ")"
			}
			status = st.state("active") + " — " + covers
		}
		if e.NodesThatCannotCheckNow > 0 {
			status += fmt.Sprintf("; %s cannot check", countOf(e.NodesThatCannotCheckNow, "node"))
		}
		fmt.Println("  Status:", status)
	}
	return nil
}

// countOf writes a count with its noun in the right number form: "1 node",
// "2 nodes", "0 nodes".
func countOf(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}
