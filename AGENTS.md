# RAT: Remote Agent Terminal

RAT gives agents shell access over MCP: persistent terminals on a remote machine. Agents can run
several long running commands in parallel without being blocked, and find them back after a
restart or a context compaction. It uses tmux as its terminal emulator, but it is not a tmux MCP
server: agents see a few tools, each serving a purpose, never tmux itself.

In effect, rat hands agents persistent remote shells: a human operator must be able to cut them
at once, and to know what they leave behind.

## Architecture

- **`tmux` package (controller)**: low level Go API over tmux, explicit (sessions are created
  and destroyed manually, no automatic behavior) but opinionated for agent usage: it exposes
  what agents need, not all of tmux, and enforces the invariants below. Its naming rule is a
  package of its own (`tmux/names`), shared with mtls and with the file naming several servers
  (`internal/servers`).
- **`mtls` package**: the TLS contract between ratd and its clients: a CA, a server named after
  its tenant and clients named after their session, generated together as a closed bundle by
  rat-tool, or issued by a sub CA of another PKI, whose CRL each side fetches and checks, and
  whose renewals each side takes while running, and the TLS configuration of each side.
- **`ratd` (MCP server)**: high level, agent facing, served over HTTP with mutual TLS. Each of
  its tools serves a purpose (list, create and close windows, send text or keys, read a window,
  wait for a command, read and write files), and composing the controller primitives to serve it
  is ratd's value: the plumbing (e.g. a session created on first use) stays hidden, to avoid tool
  and context bloat. It reads and writes files itself: tmux is its terminal backend, not its file
  backend. Next to MCP, it serves the file transfers of rat on two HTTP endpoints of its own, by
  path, their bytes never reaching a model (see `cmd/ratd/README.md`). An end of a transfer may
  be a named pipe ratd makes, which makes it a portal: a stream to or from a command.
- **`rat` (bridge)**: a stdio MCP server reaching ratd, for harnesses that can not present a
  client certificate (most of them). It has two modes, chosen by how it is started. With
  `--server` and `--bundle` it relays every message to that one ratd, as they are, presenting the
  certificate. With `--servers`, a file naming several servers, it is the bridge of all of them:
  it answers the handshake and the tool list itself, from its own release, with the nine tools of
  ratd each taking one argument more naming the server to act on and `list_servers` of its own,
  and sends each call to the server the call names. In both modes it adds what needs the machine
  of the harness, which ratd can not reach: with `--transfers-dir`, the file transfers
  `upload_file` and `download_file`, which it runs itself, a named pipe at their local end
  included, which it makes in that directory (not on Windows). In the bridge each of their calls
  names its server too: twelve tools there, eleven of them naming a server, with one transfers
  directory for all of them.
- **`rat-tool`**: the utility. It creates and inspects bundles, and checks a running ratd end to
  end, or every ratd a servers file names. It holds every secondary feature, so that ratd keeps a
  single mode and rat the two above, each chosen by how it is started.
- **`connect` package**: how a client reaches ratd: the defaults ratd and its clients share (path,
  port, the contract of the file transfers), the HTTP client presenting a client certificate and
  checking the CRL of its CA around every request, for rat, rat-tool and Go harnesses connecting
  directly, and the client side of the file transfers. The flags naming a ratd and a client
  directory, and the one naming a file of several servers instead (`--servers`), are in
  `internal/flags`, shared by rat and `rat-tool check`, with the rule saying which of them go
  together.
- **`cmd/ratd/tools`**: the definitions of ratd's tools (names, types, schemas, descriptions and
  annotations, for the facts of a machine handed as plain values), which ratd serves and rat
  reads to build the requests it relays, and the definitions of the ten tools rat serves with a
  file naming several servers whatever else it was started with, whose descriptions reword ratd's
  for a machine the bridge does not know, every sentence written in the same words on both sides
  one string reached from both; and what else the two agree on: the names of rat's own tools, the
  argument naming the server, which the two file transfers rat serves there take as well, the
  bounds of a wait, the copy hints of ratd's texts and what rat puts in their place.
- **`internal`**: what the binaries share and no other program imports: the mechanics of a named
  pipe, for the portals (`pipe`), telling that a file changed while it was read (`stamp`), the
  names of the temporary files of a transfer (`tempname`), the flags naming a ratd and a client
  directory (`flags`), the file naming several servers (`servers`), the version (`version`), and
  the directories of a sub CA, for tests (`testpki`).

A tmux session can not exist without a window: the controller creates sessions with a first
window named `main`, and a session disappears with its last window. ratd hides this from agents:
whenever a tool needs a missing session, it creates it (a concurrent creation is not an error).
An agent closing all its windows simply finds a fresh `main` on its next call.

## Principles

- **tmux is the terminal emulator.** It handles control characters, cursor moves and live UIs
  redraws. rat never parses raw terminal output: it reads the rendered screen (`capture-pane`).
- **tmux is the single source of truth.** rat keeps no cache: no output buffer, no stored
  window or pane IDs. Every read asks tmux, even if a high level operation takes several tmux
  commands. This is what allows agents to rediscover their terminals (window names, running
  commands, paths, activity) after a restart.
- **Terminal input, not command execution.** Agents act on a terminal as a human does: they
  paste text and press keys. Pressing Enter is optional (e.g. "press y to confirm"), and the
  input may answer a prompt rather than start a command. rat does not know when a command
  finishes in general: it knows which process is in the foreground, and when the bash of a
  terminal shows its prompt again, with the exit status of the command before it. A command run
  within ssh or an interpreter shows no prompt of that bash.
- **Humans peek, they do not take over.** The terminals are the agents'. A human may attach to
  rat's tmux server to watch them work, and what a peek leaves behind must not change what agents
  get: a window keeps its size, and a mode left on (copy mode, to scroll back) is left before the
  next input. Disturbing the terminals beyond a peek is on the human: rat does not guard against
  it.
- **Files, as a human copies them.** Agents also copy whole files to and from the machine,
  without a terminal: exact content, nothing on a screen, whatever the terminals are doing.
  Files are read and written on ratd's machine, as its user, never inside an ssh session or a
  container running in a terminal. Copied by path, with the file transfers of rat, their bytes
  never reach a model: ratd reads and writes them on its machine, rat on the machine of the
  harness, by paths beginning with its transfers directory only. A transfer may take a named
  pipe for a file, at an end or at both (a portal): what a command writes is copied as it comes,
  to a file or to a command reading, rat and ratd making their pipe, never starting a command
  nor stopping one.
- **What reaches a model is bounded.** Window captures and file reads are checked (text, a
  regular file) and bounded (the read budget) before being sent: what reaches a model's context
  can not be taken back.
- **ratd is the entry point, and a standard MCP server.** A harness written with any MCP SDK must
  be able to use it, with a client certificate as the only addition. rat adapts ratd for the
  harnesses that can not present one, and adds only what no ratd can do: what needs the machine
  of the harness, which ratd can not reach (the file transfers), and reaching several ratd at
  once, which none of them knows of the others. Everything ratd can do stays in ratd, standard,
  and rat is never a requirement for it.
- **KISS.** Prefer what tmux already provides over rebuilding it.

## Isolation model

| Level | Maps to | Set by | Purpose |
|---|---|---|---|
| Tenant | one tmux server (`-L rat-<tenant>`), one ratd process, its own endpoint and mTLS bundle | the server certificate of the bundle | isolation between rat instances |
| Session | one tmux session | a client certificate of the bundle | telling apart the clients of a tenant |
| Window | one terminal running `bash` | the agent, by name | a workspace |

Both names are chosen when the certificates are issued (the bundle generated, or by the PKI of a
sub CA), and carried by them: ratd reads its tenant from its server certificate, and the session
of each request from the client certificate presenting it. Agents never choose their tenant nor
their session, and a client can only reach its own session. Agents meant to share terminals share
a client certificate. The controller accepts an empty tenant (socket `rat`), ratd does not: a
tenant is always named.

**Limit:** all tenants of a Unix user run as that user. A command typed in a terminal can reach
other tenants (tmux sockets, signals, files), or even run tmux within tmux. Within a tenant, ratd
keeps each client to its session, but a command typed in a terminal reaches every session of its
tmux server (`TMUX` is kept, see `tmux/README.md`). Tenants and sessions protect against
mistakes, not against a malicious agent: real isolation requires a Unix user (or container) per
tenant.

## Invariants

- **rat owns its tmux server**: it starts it (`-D`, never daemonized), watches it and stops it.
  It refuses a socket already served by another server, which keeps a tenant to a single ratd on
  a machine (for a Unix user).
- **Stopping rat leaves nothing behind**, in three levels:
  - **Stopping ratd closes the door**: first its endpoint, so that no call gets in anymore, then
    its tmux server, every terminal and the processes attached to them. A call waiting for a
    command returns at once, and a transfer under way is cut with the door: what agents wait
    for or copy never delays the stop. The pipes ratd held for commands go last, once the
    terminals stopped. An admin stopping the service is sure that no terminal and no way in is
    left, without hunting for tmux sockets.
  - **The service manager stops what escapes**: commands detached from their terminal (`nohup`,
    `setsid`, `disown`, daemons, what a script left in the background) survive tmux. systemd stops
    them with the service, killing every process left in its control group
    (`KillMode=control-group`, the default, which must be kept), which
    the terminals must therefore stay in: tmux 3.4 and later built with systemd move each pane out
    of it when their server reaches the user bus, which ratd's tmux server runs without (see
    `tmux/README.md`). Running ratd as a service is what makes the kill switch complete: started by hand, detached
    commands outlive it. systemd sends SIGTERM to every process of the service at once, tmux
    included, then SIGKILL to those left after `TimeoutStopSec`: the terminals stop with the
    door rather than after it, and only calls in flight at that moment notice, agents losing
    their terminals anyway. Rejected, after measuring with systemd 252: `KillMode=mixed`, which
    keeps ratd's order but sends SIGKILL to everything else as soon as ratd exits, leaving
    detached commands no chance to shut down cleanly; and a stop command waiting for ratd to exit
    (`ExecStop`), which keeps both, with a shell loop in the unit. Neither leaves more behind.
  - **A dedicated Unix user bounds what was set up on purpose**: what an agent makes persistent
    outside the service (crontab, user services, ssh keys, files) is beyond it. A Unix user for
    rat alone lets the admin find and stop all of it at once, and lock the account. What was
    copied off the machine is beyond any level, the server key included, which ratd reads as that
    user: only a new bundle revokes it, or the PKI of a sub CA revoking its certificate.
- **A tmux server dying on its own is restarted** (a crash, the OOM killer, `tmux kill-server`
  typed in a terminal), by ratd, the controller only reporting the exit. Its terminals and their
  commands are lost, as when ratd stops. Repeated deaths make ratd exit, for its supervisor to
  notice.
- **Terminals are the same on every machine**, whatever the user configuration and rat's own
  environment: bash, starting at home, a neutral UTF-8 locale, no pager, bracketed paste, a
  fixed size.
- **Terminals are found by name**: tenant, session and window names are plain names, validated
  before reaching tmux, and targeted exactly. A window name is unique in its session; tmux IDs
  are never used nor stored.
- **Agent input reaches the terminal as is**: text is pasted literally, as a human pastes, never
  interpreted by tmux (not even by a mode a human left the terminal in), and Enter is only
  pressed when asked. A text that can not reach it as is (control characters) is refused, never
  altered.

How the tmux controller keeps them, and the tmux pitfalls behind each of them, are described in
[`tmux/README.md`](tmux/README.md).

## Open questions

- **Output redaction** (MCP layer): configured words or patterns masked in window captures and
  file reads before they are sent. Agents keep using the secrets on the machine (they have a
  shell to do things), but their values do not travel back to the model, its logs or
  transcripts. Best effort only: it matches the literal output, not an encoded or split value.
- **A server key out of the agents' reach**: ratd started as root, reading the key, then
  dropping to its user before starting tmux, so that a stolen key can not outlive a stop. The
  cost: a privileged start, the environment systemd sets for the user (`HOME`, `USER`…) for ratd
  to rebuild, which terminals inherit, and launchd on macOS. Rejected: systemd credentials
  (`LoadCredential=`), whose directory the user of the service reads, agents included; tmux and
  ratd under two users, which opens the tmux server to another user; refusing the key to
  `read_file`, which a `cat` in a terminal bypasses.

## Working on rat

rat is built with agents, and every agent session starts from scratch: it sees what the code
does, not why. The why (which alternatives were tried and dropped, which invariant a line
protects, which tmux behavior a detail works around) is what gets lost first. Once it is gone,
changes pile up as patches around the structure instead of through it, until nobody can tell
what is safe to change. The rules below keep the why alive: written where the next reader will
look, and enforced by tests where it can be checked.

### Where the why is written

- **Package documentation** (`doc.go`, plus a README in the package when it needs room) holds
  the design: the problem the package addresses and what it leaves out on purpose, its concepts,
  how it relates to the other packages, and its design decisions along with the alternatives
  that lost. A decision spanning several packages is written once, in the package that owns it,
  or in this file when none does.
- **Doc comments on declarations** hold the contract: what it does and returns, the state it
  leaves after success and after failure, what the caller can count on and what the caller must
  do. Not how it does it: the implementation may change, the contract should not. When the
  contract goes against Go habits or looks like a bug, give the reason in a sentence: godoc
  readers never see the body.
- **Comments inside bodies** hold the local reasons. A body reads as a series of steps; comment
  a step when its purpose, the invariant it keeps or the alternative it avoids is not obvious.
  Only the chosen path is visible in code, so name the rejected ones when they were real
  contenders. Never paraphrase the code below: it adds nothing and will drift.
- **Names** carry meaning too: a name stating its concept needs less comment.
- **The README and the manual** are for the people using rat, not its design: the README tells
  what rat is and how to try it, for a sysadmin evaluating it on a machine of their own; the
  manual (`MANUAL.md`) how to run it in production: deployment, security, the file transfers,
  the shell configuration of the terminals. What a reader needs before trying rat goes in the
  README, the rest in the manual, keeping the README short enough to be read.

Everywhere:

- Write what the next reader needs, not everything. An explanation nobody maintains ends up
  wrong, and a wrong explanation is worse than none.
- Update an explanation in the same commit as the code it explains. When they disagree, one of
  them left the design: find out which (ask if unsure) instead of aligning one on the other.
- Explanations stand on their own. Never justify something by pointing to a plan, a ticket or
  a conversation: those vanish, the code stays.

### Tests

Comments rot quietly, tests break loudly. When a decision can be checked, write the check.

- A bug fix comes with a regression test that fails without the fix.
- A test's doc comment states the behavior it protects.
- Failure paths are tested, not only the happy ones: most of rat is about what happens when
  tmux or the processes it runs misbehave.
- Tests drive a real tmux, which rat cannot work without: a test run lacking tmux fails instead
  of skipping, since a green run that tested nothing is a false signal.
- The tmux tests also run with the oldest tmux supported, in a Docker container
  (`TestMinimumTmux`): Docker is required as well, and `-short` skips it, as an explicit choice
  to test less.
- CI (`.github/workflows/tests.yml`) runs them with the tmux of several systems, from the oldest
  supported to the newest Fedora packages, and on macOS, at each push and once a week: what rat
  relies on changes from one version of tmux to the next, without a commit here.
- rat's transfers are tested against ratd itself, built from this tree and run as a process, for
  what ratd does by itself, successes and refusals; against a fake ratd for what a test must
  provoke (a cut, a stall, a lost answer), whose answers on the way are compared with ratd's (see
  `cmd/rat/ratd_unix_test.go`). They need the go command too, which the containers of CI lack: CI
  runs them on Ubuntu and macOS. No build tag keeps them out of `go test ./...`: `-skip RealRatd`
  is the explicit choice to test less.
- rat and rat-tool are released for Windows too, where no test runs: their packages build there
  all the same, tests included, CI vetting them for Windows.

### How we work

A guideline rather than a rule: rat is built with a human in the loop, closer to pair
programming than to reviewing results at checkpoints. It is slower, and it is what catches what
tests written in advance do not: most pitfalls described in `tmux/README.md` were found this way.

- Work in small steps, bottom up, each one building and passing its tests on its own: one
  commit, read by the other side before the next step starts.
- Surface what a step reveals (a tool pitfall, a doubtful choice) as soon as it is found, with
  its evidence, rather than fixing it silently among other changes: the finding is what the
  reader needs to challenge, and challenging it often leads to a better design than the fix.
- Read adversarially, whoever wrote: question every decision and every comment. A question from
  the reader means the code or its explanation misses something: answer it in the code (a
  comment, a name, a test), not only in the conversation.
- Longer autonomous iterations, reviewed at checkpoints, fit mechanical changes. The design, and
  anything touching the invariants, goes step by step.

### Code conventions

- Exported errors are sentinels named `ErrXxx`, wrapped with `%w`.
- The three binaries share their command line conventions: `urfave/cli` v3 (long and short
  flags, the same help), rather than the standard `flag` package, whose flags and help differ. A
  flag is given once (`OnlyOnce`), lists aside (`--client`): the last value silently winning would
  hide a mistake in a copied command line. `--version` tells the version (`internal/version`).
- Logs go through `log/slog`, text handler, on stderr: readable in `journalctl` and in a
  terminal. In the journal, ratd's lines leave the time and level to journald (see Logs in
  `cmd/ratd/README.md`).
