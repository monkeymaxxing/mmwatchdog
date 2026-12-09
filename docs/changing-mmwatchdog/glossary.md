# MMWatchdog glossary

Use the glossary's terms below in configuration, CLI output, JSON, and
documentation. Preserve standard hostname, HTTP Host, SSH host key, and
systemd restart vocabulary. Distinguish an attempted recovery action from
confirmed recovery, and an observation from an incident, event, or delivered
alert notification. The [how MMWatchdog works](../how-it-works.md) page
introduces the glossary's terms for users.

| Term | Meaning |
|---|---|
| node | A monitored machine. |
| check group | A named configuration container (`check_groups`) for a monitored object, such as an application. The check group states the timings of the check group's checks and recovery. |
| check | An independently observed rule inside a check group (`checks`). |
| standalone node | A node that runs MMWatchdog without a fleet hub. |
| joined node | A node that reports to a fleet hub. |
| node monitoring process | The one systemd-managed `mmwatchdog` process on each node. The node monitoring process owns configuration, observations, incidents, maintenance, recovery attempts, the event history, and alert delivery. |
| node check worker | A goroutine inside the node monitoring process that performs one bounded run of a check and returns an observation. |
| fleet hub role | The optional role that `fleet_hub_role:` enables in one node monitoring process: it accepts node status reports, holds the fleet's alert settings, notices silent nodes, and delivers fleet alerts. |
| fleet settings | The settings that joined nodes copy from the hub: alert destinations and the destinations' credential file contents. Fleet settings also include the destinations whose services keep incidents, fleet timings, the hub's silence severity, the hub's raise to `sos`, and the destinations for the hub's silence alerts. |
| hub-outage alerter node | A joined node that the fleet hub selects to send a direct alert when the hub stays unreachable. The hub selects two joined nodes from the fleet. In a fleet of two nodes including the hub, the hub selects the only joined node. |
| node status report | The snapshot of its current monitoring status that each joined node sends to the hub, with a bounded batch of its events and readings. |
| fleet alert grouping | The hub sends the first matching alert at once and combines nearby matching alerts from several nodes into one message. For a finding with an exact finding, the hub sends one alert per exact finding across the fleet, and later nodes in updates on the shared tick. |
| shared tick | The times at which the hub sends the updates about nodes newly affected by an exact finding already announced: the multiples of `send_newly_affected_nodes_every` since 1970-01-01 00:00 UTC, such as 00:00, 06:00, 12:00, and 18:00 UTC with the default `6h`, the same for every key. |
| run | One execution of a check. A run produces one observation. |
| observation | The result of one run: `ok`, `failed`, or `unknown`, with its time and evidence. |
| failing time | The time from a check's first failed run until the check has been healthy for `recovered_after_healthy_for`. |
| incident | A problem that has lasted `alert_after_failing_for`, with an identity and a lifecycle that opens and resolves. An observation is not an incident. |
| event | A recorded occurrence, such as an incident that opens or resolves. |
| alert notification | The delivery of an event to an alert destination. An alert notification can be queued, retried, delivered, or fail, independently of the monitored service. |
| recovery action | An attempted restart of a systemd unit or a recovery command. A successful recovery action does not prove that the problem is fixed. |
| recovery | Confirmed health: the check has been healthy for `recovered_after_healthy_for`, which ends the failing time and resolves an open failure incident. |
| keep a check quiet | What MMWatchdog does while a check named in the quiet check's `no_alerts_or_recovery_actions_while_these_checks_fail` is in the named check's failing time: MMWatchdog sends no alert of the quiet check and takes no recovery action because of the quiet check. |
| quiet time | The time while MMWatchdog keeps a check quiet. Quiet time ends with the quiet check's own first run after the failing time of the check that the quiet check names. |
| measurement | A named number that a check produces, such as `memory_used_percent`. |
| reading | One value of a measurement at one time. |
| measurement history | Where a node keeps the readings of every scheduled run, in a file of its own, for a time and up to a size that the node's settings state. |
| measurement history on the hub | Where a hub keeps the readings that its joined nodes send. Settings, files, and JSON call the hub's measurement history the measurement history of nodes (`measurement_history_of_nodes`). |
| node group | A named selection of nodes (`this_node_is_in_node_groups`). Never write the bare word "group", because "group" could mean a check group or a node group. |
| validation warning | A remark about a valid configuration that will probably not do what its author expects. `mmwatchdog validate` and `mmwatchdog reload` print validation warnings. A validation warning never makes the configuration invalid. |
| validation error | A fault that makes the configuration invalid. |
| module | The code that does the work of one check or of one alert destination. A check or a destination names exactly one module, by the module's name, such as `http` or `slack`. In user overviews, speak in terms of **built-in checks and alert destinations** and **custom checks and alert destinations**, noting once that MMWatchdog packages each one as a module. |
| inputs | What a check or a destination writes below the name of its module. |
| kind | Where a module comes from: core, official extra, or the project's own. Never write "kind" for the module of a check. |
| core module | A built-in module that is compiled into the `mmwatchdog` program. |
| official extra module | A built-in module written in Starlark that the MMWatchdog project writes and keeps in `official_extra_modules/` of the MMWatchdog repository and of every release. |
| custom module | A Starlark script or an executable that the people who run MMWatchdog write, in `mmwatchdog_external_modules/` of their deployment project. MMWatchdog's CLI output and detailed reference docs also call it a **module of the project's own**. |
| destination module | A module that delivers alerts. |
| primitive | One of the functions through which every module reads the node, such as `read_file`, `run_command`, and `http_request`. |
| module description | What a module's inputs, measurements, and examples are. A core module's description is built into the `mmwatchdog` program. Every module that is not core has the file `module_description.yml`. |
| finding | One of several things that one run of a check reports as failed, such as one failed systemd unit. Each finding is a separate incident. |
| exact finding | One line, beside a finding's `id`, that names the finding's problem precisely, such as the package, its installed version, and the advisory. Two nodes with the same exact finding have the same problem. Only a module supplies an exact finding. |
| set-aside entry | An entry of the hub's `set_aside_findings.yml` that sets one exact finding of one check's finding aside after an investigation: the hub sends no alert below `sos` for a node incident with that exact finding. |
| controller machine | MMX's term for the machine where a person runs `mmx`, such as a laptop. MMWatchdog runs nothing on the controller machine. The `mmwatchdog` file in a deployment project is the Linux program for the nodes. |
| title | The one short line of an alert. |
| body | Everything of an alert except its title. |
| notice | An alert event without an incident, such as `rebooted` or one sent with `mmwatchdog send-notice`. |
