# MMWatchdog development

## Product goal

Small, boring, single-binary server monitoring in Go: quiet by default,
alerting only when a person must act, with plain readable config that coding
agents write and humans understand, and minimal ongoing upkeep. Reject
operational theater and noisy checks.

**Read the [documentation map](docs/changing-mmwatchdog/documentation-map.md) before you change
behavior, a name that users read, or a document.** The documentation map says
which document owns each kind of fact, how module pages are built, and what
else to update when something changes. Keep each fact in the document that
owns it.

The acceptance contracts live in [docs/changing-mmwatchdog/acceptance.md](docs/changing-mmwatchdog/acceptance.md), not
in the README. Use the acceptance contracts and the
[acceptance checks](docs/changing-mmwatchdog/acceptance.md#standalone-acceptance-checks) to
decide when work is complete. For review, use the acceptance contracts'
typical deployment and correctness-blocker criteria.

The [release plan](docs/changing-mmwatchdog/design/README.md) owns the
[product principles](docs/changing-mmwatchdog/design/README.md#product-principles), the status
of each feature, and the remaining work. Update the release plan's status
table when a feature lands.
The [design documents](docs/changing-mmwatchdog/design/README.md#design-map)
specify the complete release-1 product. [How MMWatchdog works](docs/how-it-works.md) and
the [module pages](docs/reference/modules/README.md) describe the built behavior and
its limits, and [How MMWatchdog works](docs/how-it-works.md) explains the
parts of MMWatchdog and how they work together. Daemon changes follow the
[implementation rules](docs/changing-mmwatchdog/implementation-rules.md).

## Public terminology

Use the exact terms in the [MMWatchdog glossary](docs/changing-mmwatchdog/glossary.md)
in configuration, CLI output, JSON, and documentation. Preserve standard
hostname, HTTP Host, SSH host key, and systemd restart vocabulary. Distinguish
an attempted recovery action from confirmed recovery, and an observation from
an incident, event, or delivered alert notification. The
[how MMWatchdog works](docs/how-it-works.md) page introduces the terms for users.

## Reference projects

Reference projects inform our understanding of problems and possible
solutions. MMWatchdog's specification, configuration schema, command syntax, and
implementation are developed independently.

- [Inspeqtor](https://github.com/mperham/inspeqtor): its Go source may be read
  to understand its approach to checks and operating-system interaction. Use
  Inspeqtor's Go source for ideas only. Do not copy, adapt, translate,
  vendor, or link Inspeqtor's code into MMWatchdog, including its tests and
  examples. Implement against our requirements and the underlying system
  interfaces.

  Inspeqtor's documented
  [design](https://github.com/mperham/inspeqtor/wiki/Design),
  [deployment handling](https://github.com/mperham/inspeqtor/wiki/Deployments),
  and [recurring jobs](https://github.com/mperham/inspeqtor/wiki/Recurring-Jobs)
  provide ideas for init-system ownership, expiring maintenance, and expected
  successful-job reports.
- [Monit](https://mmonit.com/monit/) and [M/Monit](https://mmonit.com/): use
  their documentation to study behavior and operating workflows. Monit's
  documented
  [service checks](https://mmonit.com/monit/documentation/monit.html#Service-checks),
  [test actions](https://mmonit.com/monit/documentation/monit.html#ACTION), and
  [fault tolerance](https://mmonit.com/monit/documentation/monit.html#FAULT-TOLERANCE)
  are the primary behavioral references for the standalone design. Monit's
  and M/Monit's source code is not an implementation reference for MMWatchdog.
- Do not copy or adopt Inspeqtor's, Monit's, or M/Monit's specifications or
  configuration languages. MMWatchdog owns its scope, behavior, schema, and
  syntax. Examples and tests are written for MMWatchdog's design.

The [MMX product principles](https://github.com/monkeymaxxing/mmx/blob/main/docs/changing-mmx/design/README.md#product-principles)
provide the shared direction: a clear happy path, AI authors and human
readers, and a deliberately small core.

## Compatibility between releases

**MMWatchdog is released (since 0.1.0). Every change keeps the promises in
[Compatibility between releases](docs/changing-mmwatchdog/design/README.md#compatibility-between-releases).**

- A patch release, such as 0.1.1, makes no incompatible change. An
  incompatible change makes the next release a minor release, such as 0.2.0:
  a configuration file that no longer validates or behaves as before, a
  renamed or removed command, flag, or result field, or a state file that the
  new release cannot read.
- A state file that the new release cannot read needs a migration, or a
  documented reset that says what the user loses.
- The release notes of each release record every incompatible change, under
  "Changes you must act on", with the edit or the step that a user needs.
  [Release MMWatchdog](docs/changing-mmwatchdog/releasing.md) says how to
  write that section.
- A fleet hub accepts the node status reports of nodes one minor release
  older than the hub. Keep those report formats readable for one minor
  release.

Within the compatibility promises above:

- Implement the current agreed design directly. Delete superseded code and
  replace or remove tests that assert discarded behavior.
- Do not add backward-compatibility layers, legacy-state readers, migrations,
  deprecation paths, or historical-format fixtures beyond the promises above.
  Add a compatibility requirement only for a concrete need explicitly agreed
  with the user.
- Test current requirements and meaningful failure cases. Do not add tests
  merely to freeze existing behavior or preserve the history of a bug.
- Reset disposable test state when its format changes. Do not build migration
  machinery for test data.
- Keep verification proportional to the change.
- Update implementation, tests, and owning documentation together so they
  describe one current design.
- Documents describe the current build only. Delete completed plans, fixed
  findings, superseded results, and "we found X, so now Y" narratives; Git
  history keeps them.

Follow [docs/changing-mmwatchdog/testing.md](docs/changing-mmwatchdog/testing.md) for relevant test commands, short
fixture timings, and ownership and locking of MMWatchdog's isolated test environments.
[Test in levels](docs/changing-mmwatchdog/testing.md#test-in-levels): while iterating, run the
tests of the Go packages changed by the work. After an ordinary change,
run the affected VM suites on Debian 13 and Ubuntu 26.04. At a stage's end,
run the stage's new and changed suites once on every target distribution.
Every suite runs on every target distribution only before a release and
after changes to the test harness or base VMs. A test never depends on the
machine's speed.
Even when a rerun passes, find and fix the cause of the test failure at once.
See
[tests that never depend on the machine's speed](docs/changing-mmwatchdog/testing.md#tests-that-never-depend-on-the-machines-speed).
