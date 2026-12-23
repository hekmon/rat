# rat: design

This document explains why the bridge is built the way it is: the design decisions and the
alternatives they rejected. What it is is described by its godoc (`doc.go`); why a bridge exists
at all, and which clients are left out, is in the Topology section of the ratd README.

## Two modes

```
rat --server HOST:PORT --bundle DIR [--transfers-dir DIR] [--log-level info]
rat --servers FILE [--transfers-dir DIR] [--log-level info]
```

How rat is started chooses the mode, and nothing else: `--server` and `--bundle` together reach
one ratd, relaying every message to it (Relay below); `--servers` alone reaches every server a
file names, rat answering the handshake and the tool list itself (Several servers below). Any
other combination of the three refuses the start, with an error naming the flags: one way of
naming servers per command line.

- `--server` has no default: which machine to reach is the whole point of the configuration.
  `HOST:PORT` rather than a URL: the scheme is always `https` and the path always `/mcp`, less to
  get wrong. An IPv6 address goes between brackets.
- `--bundle` is a client directory of a bundle (`clients/<name>`, see package `mtls`): its
  certificate names the session.
- `--servers` is the path of a file naming several servers, each with its address and its bundle
  directory (package `internal/servers`).
- `--transfers-dir` offers the file transfers between this directory and the machine of a ratd
  (see File transfers): not offered without it, and with `--servers` each of their calls names the
  server it copies to or from, as every other call does there.
- Nothing else: no configuration file of rat's own, no environment variable.

The three flags are declared once, in package `internal/flags`, with the rule saying which of them
go together, shared with `rat-tool check`: a harness command line is checked by copying them from
it, with the same names and the same checks. None of the three is required to the command line
library, which can not tell that two flags are required together but only when a third one is not
given: the rule refuses what does not go together.

At startup, rat loads and checks its client directory (key matching the certificate, CA, role,
validity, name, see package `mtls`): a failure is written on stderr before it exits, and the
harness shows a server that failed to start. It warns on stderr in the last tenth of the
validity, a year for a bundle (see Expiry in `mtls/README.md`), then every day while it runs, of
the certificate in use: a rat runs for weeks, and would otherwise tell nothing of a certificate
left unrenewed until every request fails. It does not contact ratd before the first message, nor
fetch the CRL of its CA (see Revocation in `mtls/README.md`): a ratd or a PKI briefly down does
not fail the startup of the harness, the first request tells. With `--transfers-dir`, it checks
that the directory exists, and resolves it, links included: the path resolved is the one local
paths begin with, an absolute path through a link naming the directory being refused.

With `--servers`, the file is read and the bundle of every server is loaded the same way, when rat
starts: a file the reader refuses refuses the start, with its error, while the harness still shows
it. A bundle that does not load fails its server alone, told on stderr (`server not loaded,
name=…, address=…, error=…`): one bad bundle among several must not stop the others, every call
naming that server being answered telling so, and `list_servers` naming it. rat starts even when
no server of the file loaded. The file is read once: a server added, removed or corrected while
rat runs is seen when rat is started again, and a server not loaded stays so as long as rat runs.

## Relay

With `--server` and `--bundle`, every message of the harness goes to that one ratd, which answers
the handshake, the tool list and every call: the bridge interprets nothing of them.

- **JSON untouched.** rat reads stdin as newline delimited JSON-RPC (up to 16 MiB per message,
  as the stdio transport of the SDK reads it), and posts each line as read, surrounding
  whitespace aside. It writes the body ratd answers on a line of its own, trimmed of the
  whitespace at its two ends, and compacted when line ends are left inside it (every
  insignificant whitespace byte outside the strings removed, not only the line ends), but not
  decoded and encoded again: not the stdio transport of the SDK, which does. It reads inside a
  message only to prepare its request, never to rewrite it. With a transfers directory, three
  exceptions in this mode: rat adds its two tools to the answer of ratd to `tools/list` (decoded and
  encoded again, the last page only), answers their calls itself, never relaying them, and names
  them in the copy hints of the texts of ratd (see File transfers).
- **HTTP side**: a client of its own for the Streamable HTTP transport, reduced to what a
  stateless ratd answering in JSON needs: one POST to `https://HOST:PORT/mcp` per message,
  answered by a JSON body (a response) or by 202 (a notification).
- **What is read, for the headers.** `Content-Type` and `Accept` (both media types, as the
  specification requires) are fixed. The rest comes from the message:
  - `Mcp-Protocol-Version`: from protocol 2026-07-28 on, each request carries its version in
    `_meta` (`io.modelcontextprotocol/protocolVersion`), which ratd requires in the header too;
    older protocols negotiate it once, and rat keeps the version of the result of `initialize`
    for the messages after it.
  - From 2026-07-28 on, the standard headers derived from the request: `Mcp-Method`, `Mcp-Name`
    (the tool or prompt name, the resource URI), and `Mcp-Param-*` for the arguments of a tool
    annotated `x-mcp-header`, which rat computes from the input schemas of package
    `cmd/ratd/tools`, built with it.
  - `notifications/cancelled`: see Cancellation.
- **Requests are relayed concurrently**, each response written to stdout as it comes (JSON-RPC
  identifiers match them), one message at a time. Batches (protocol 2025-03-26) are relayed as
  they are, with the negotiated version only.
- **An HTTP transport of its own** (`connect.HTTPClient`), with the client configuration of
  package `mtls`: setting it on `http.DefaultTransport` would change a global of the process,
  and a bare `http.Transport` loses the defaults (proxy from the environment, dial and handshake
  timeouts).
- **Through the proxy of the environment**, as other HTTPS clients go (`HTTPS_PROXY`, `NO_PROXY`
  to bypass it; never for a loopback address): the proxy is named when starting, and in the
  failures of requests not reaching ratd, as Go reports a proxy refusing ratd (a CONNECT
  answered 403) with a bare `Forbidden`. Its password, if any, is never told. Go reads the
  environment once per process: the MCP SDK has it read when its packages initialize, so that a
  program changing it afterwards changes nothing.
- **No connection state** beyond the negotiated version and the calls in flight: a ratd restart
  only fails the requests sent meanwhile.
- **Stopping**: at the end of stdin (the harness leaving) or on SIGTERM or SIGINT, rat ends the
  calls in flight and exits, rather than waiting for them. Once they ended, it cuts the file
  transfers under way, an upload sent whole included, whose answer a cancel waits for but nobody
  would read then, canceled or not: the context of `connect.Upload` cuts it whatever was sent,
  apart from the cancel of the agent, a context being done once. It waits for them to remove
  their temporary files; an upload ratd already received whole may still be written, one written
  in place may be left partly written, nobody left to tell the agent, and a download rat received
  whole is still put in place, a cancel of the agent alone stopping it then (`cancel`, see File
  transfers). A
  file system that stops answering in the transfers directory (a stale NFS mount) holds the
  transfers reading or writing it, and so the stop, until it answers: no call waits for it longer
  than its wait, and the transfers of other paths go on, each job checking its local side outside
  the lock of the jobs.

### Cancellation

Before protocol 2026-07-28, a client and a server share a session, and a client cancels a call
with `notifications/cancelled`, naming it. From 2026-07-28 on, there is no session: each POST is
the whole life of its request, and a cancellation posted on its own reaches nothing (a stateless
server keeps no state, and behind a load balancer may not be the same instance). Cancelling is
ending the HTTP request, which ratd propagates to the call (`PropagateRequestCancellation`).

The harness still cancels with the notification, on stdio. rat keeps the calls in flight by
identifier (as JSON-RPC compares them: 1 and "1" differ), registered before relaying them and
dropped once done, and ends the request of a call canceled. Nothing is written for it, as
JSON-RPC expects no response to a canceled request, unless rat had already taken its answer to
write it: a call is canceled or answered, one or the other, a cancel coming too late then. The
notification is relayed all the same. Whatever the version: before 2026-07-28, ratd lets the call
finish, within its 10 seconds, and what a `wait_window` waits on top.

Canceling a call ending in tmux kills its tmux client, which pastes all of a text or none of it
(see `tmux/README.md`).

Rejected:

- **Relaying through the connection of the SDK client**: it takes the version of a request from
  its `_meta` (go-sdk v1.8.0), but learns the version negotiated by older protocols only through a
  hook that the SDK's own `Client` calls after initialize (unexported, `sessionUpdated`): their
  requests after initialize would lack the version header, and ratd would assume 2025-03-26,
  silently downgrading the protocol. It decodes and encodes the messages again, and gives up
  after its retries when ratd goes down, a new connection losing the negotiated state.
- **An SDK client and server repeating the tools and instructions of ratd**: the bridge would
  interpret everything, and change with ratd.

The cost: rat implements the client headers of the transport, and must follow their evolution.
`rat-tool check` uses the SDK `Client`, which keeps ratd verified as a standard server.

## Several servers

With `--servers`, rat is the bridge of every server the file names. One rat per machine repeats
the same nine tool definitions in the context of a model, machine after machine, about 7 kB
each, where only the machine to act on differs: here the nine are served once, each taking one
argument more, `server`, naming the machine, and a tenth tool of rat's own, `list_servers`, names
them. With `--transfers-dir`, two more, the file transfers of rat, which take that argument as
well: twelve tools, eleven of them naming a server.

- **rat answers the handshake and the tool list itself**, with the MCP library (`mcp.NewServer`
  over `mcp.IOTransport`), rather than by hand: the library is what answers the same messages
  inside ratd, so a new protocol version arrives with an upgrade of it. The cost, taken: two
  engines in one binary, and what the library does with input no working harness sends becomes
  what rat does (a line that is not JSON-RPC, or over 16 MiB, ends the session, the calls in
  flight losing their answers; a batch ends it from protocol 2025-06-18 on; a second call reusing
  the identifier of one in flight is dropped), where the relay answers an error and reads on.
  It declares tools alone among its capabilities, with no notification of a changing tool list:
  it answers no logging call in that mode, and its tool list never changes while it runs.
- **The tool list is its own release's, and depends on no server.** With several servers one is
  always down or of another version, and a list that changed with them would make an agent's tools
  come and go: the same bytes are served whether every server answers, none loaded, or none
  answers. A tool a newer server has is therefore not offered, a tool a server lacks is refused by
  that server, and a description may not match a server of another version, which `list_servers`
  tells. The definitions live in package `cmd/ratd/tools`, next to ratd's: a sentence written in
  the same words on both sides is one string there, reached from both, so that neither drifts.
- **No fact of a machine in a description.** The read budget and the size of a screen are each
  server's, and what holds in its terminals (prompts, exit statuses, bracketed paste, pipelines)
  differs from one to the next: no description of `send_text`, `wait_window`, `list_windows` or
  `create_window` is true on every machine. Those four name what varies and point at
  `list_servers`, which gives for each server what the ratd of that machine says of itself — its
  instructions, as it wrote them; `read_window` and `read_file` name the read budget as that
  server's, set by its admin, no value of it written anywhere in rat. Those instructions are not
  rat's own: a harness may not pass instructions on, so nothing an agent needs lives there alone.
- **The latest protocol version to every server, and no `initialize`.** Every request rat sends
  carries `Mcp-Protocol-Version: 2026-07-28`, the standard headers of that version and, in its
  `_meta`, the protocol version and an empty object as the capabilities of a client, which a
  server of that version requires. Every ratd released up to v0.4 serves a call that way with no
  handshake (measured), and one version in every request lets a rat age past the servers it
  reaches; a server that does not accept it refuses the call, and rat tells so. rat asks nothing
  of a server, answering its harness itself, so the capabilities it sends are empty. The
  identifiers of those requests are rat's own: the identifiers of the harness are the library's.
- **rat keeps nothing of a server** between two calls: no tool list, no instructions, no version,
  nothing but the HTTP client of each bundle and what package `mtls` holds per client directory.
  It costs a request per server at each `list_servers`, and it is what lets a server repaired, or
  started again, be seen without starting rat again.
- **A call names its server, and rat checks the name itself.** The `server` argument is a string
  whose `enum` holds the names, last among the properties and last in `required`; the enum is what
  the model reads, not a gate. The tools are registered with `(*Server).AddTool`, which serves the
  schema as it is and validates nothing: asked to validate, the library would answer
  `validating "arguments": … enum: …` of its own, and the sentences naming the servers rat reaches
  would never be read. The member naming the server is taken out of the arguments by their bytes,
  every other byte left as it arrived: decoded and encoded again they would gain the defaults of
  their schema, and the call reaching the server would not be the call the agent sent.
- **A refusal is a tool result marked as an error**, never a protocol error: a tool result reaches
  the agent, which can then call `list_servers` or name another server, where a protocol error is
  the harness's to read. A call naming no server, one that is not a string or one given twice (the
  same mistake: which of two the server would read is not for rat to guess), a name the file does
  not hold, a server whose bundle did not load, a server rat could not reach and a server that
  refused the call each get their own sentence. A call the harness cancels gets one too: the
  library writes a response for every call its handler returns from, so a canceled call can not be
  left unanswered, and what the server had already done stands.
- **The bytes of a server's result reach the harness as they are**, compacted, always (the
  whitespace between the values removed, the space inside a string kept) and nothing else of them
  changed, whatever fields they hold. The result type of the library drops the fields it does not
  know at every level, reorders its keys, re-escapes some characters, passes its numbers through
  float64 and fails altogether on a content type it does not know (measured): the handler leaves the
  bytes for a receiving middleware, which hands the library a result type of its own, written as it
  is. From protocol 2026-07-28 on the library adds its own `_meta` and the kind of the result to a
  result it writes itself; a result of a server carries the server's.
- **A value of a server that rat writes inside a line of its own** (the version a server tells, the
  message of an error it answered, the sentence saying why it did not answer) is written as it is
  when it is clean (valid UTF-8, every rune printable), and as `strconv.Quote` writes it otherwise,
  the rule `rat-tool check` follows for what comes from outside: unquoted, a line end in such a
  value writes lines that read as rat's own, and an escape sequence reaches a terminal. The
  instructions a server gives `list_servers` are not written that way: every line of them is
  indented by two spaces, a paragraph meant to be read being hidden by quoting it whole for one odd
  character. Nothing bounds them beyond the 16 MiB rat already refuses of an answer.
- **`list_servers` asks every server at the same time**, each request bounded as a call is: a tool
  asking every server can not be left waiting for the slowest, and a server that times out is a
  server that does not answer. It asks `server/discover`, which is what a client of that protocol
  version asks, and which is not `initialize`, removed in that version. A server that answers an
  error to it answered: it is told as one that tells nothing of itself.
- **The file transfers are offered here too**, with `--transfers-dir`: `upload_file` and
  `download_file`, each call naming the server it copies to or from, which rat runs itself against
  that server, as the relay runs them against its one ratd (see File transfers). One transfers
  directory serves every server, a local path naming one file whatever the server: an upload is a
  job per server, so one file goes to the same path on two machines in two calls, both arriving,
  where a second download into a local path a job already holds is refused, told which server holds
  it and from where. Rejected: a directory per server, which would make `--transfers-dir` a
  directory of directories where it names the directory the paths are relative to; and a second rat
  per machine for the transfers alone, which brings back the tool definitions this mode exists to
  serve once.
- **Stopping works as in the relay** (see Stopping): rat ends what is in flight and exits rather
  than waiting for it, then cuts the file transfers under way and waits for them to remove their
  temporary files and delete their pipes, a deletion the system refuses named in rat's log, a stop
  having nobody to answer. What ends it differs: the end of stdin, SIGTERM or SIGINT
  as in the relay, and a message the library refuses, which ends its session, rat having nothing
  left to do either way.

Rejected: a tool list learned from the servers, or merged from them, which would come and go with
them; naming the facts of each machine in rat's instructions alone, which a harness may not pass
on; one protocol version per server, negotiated with each, which costs a handshake per server and
keeps rat to the oldest; `mcp.AddTool`, whose validation answers its own words in place of rat's.

## File transfers

`write_file` and `read_file` move content through the context of a model. A file an agent only
moves (a binary, an archive, a build output) takes a program on each machine to copy by path:
ratd on its own (see File transfers in the README of ratd, for its endpoints), rat on the machine
of the harness. With `--transfers-dir`, rat offers `upload_file` and `download_file` and answers
their calls itself, over the transfer endpoints of ratd (package `connect`): the relay adds them to
the tool list ratd answers, the bridge serves them in its own list, where each of their calls names
its server (see Several servers). Without it, rat relays or bridges alone: upgrading rat never
widens what agents can do on the machine of the harness.

**The transfers directory is the boundary, by its path.** The permissions and sandbox of a harness
cover its own tools, not what an MCP server does by itself, and a text on a remote screen could
otherwise mislead an agent into sending `~/.ssh/id_ed25519`, or overwriting `~/.bashrc`. A local
path, relative, is joined to the directory, which the descriptions name; absolute, it must begin
with it: checked on the path cleaned, by whole names, a path going up (`..`) or naming another
directory refused. That prefix is the contract, not a sandbox: rat opens the path as the system
opens any, a symbolic link among its directories followed wherever it leads. Only the user who
chose the directory, or the agent rat works for, can put such a link there, and it is their call:
there is nobody for rat to guard against. Rejected: confining the paths to the directory
(`os.Root`), which refused such a link, a protection against nobody that broke a link put there on
purpose. Remote paths stay free: the agent has a shell there.
`overwrite` guards against mistakes, not against a misled agent, which can set it too: the
directory must be one of its own, as a new `.git/hooks/pre-commit` in a project is code execution.

**Jobs, found by their paths and their server.** A transfer can outlast a call, which several
harnesses cut at 60 seconds: it runs in rat, as a job kept in memory. A call waits for it 50 seconds
at most, as `wait_window` does at most; a longer one goes on, the call telling its progress (the
bytes of the size, the rate over the last 30 seconds, a rounded time left, or that nothing moved),
for the agent to wait its own way (a `sleep` in its shell) or to do something else. A job is
identified by its destination, which one transfer at a time writes, and, for an upload, by the
server it writes to: a remote path is a file on each machine, which two uploads must both reach,
where a local path is one file for every server, which one download at a time writes. A job is found
by its paths and its server, as terminals are by name: a call with the same paths on the same
server, asking for the same transfer, waits for the rest, or tells how it ended, once, whatever its
overwrite and `in_place`. The same paths asking for another transfer is not that job and does not
join it: a portal is not the plain copy of its paths, and a pipe at one end is not a pipe at the
other, so a call differing in `local_pipe` or `remote_pipe` is refused, telling which transfer is
under way and that `cancel` finds it by its paths whatever its ends — where it used to be told the
progress of that copy, with no pipe made for it anywhere. The job keeps what the call starting it
asked, and every answer tells what the job did, never what the joining call asked: an upload
replacing a file tells whether it put a new file in its place or wrote into it, and a refusal
telling to set overwrite (a file existing) or `in_place` (a new file denied its place) may reach a
call that set it, the same call again then copying as asked. To copy with other options, the agent
cancels the job, or lets it end and be told, then calls again, which the descriptions tell. Another
source to the same destination, or the same source on another server, is refused while it runs,
telling which server holds it, and once it ended, its outcome not told yet, the call tells that
outcome, as a cancel naming another source does, and forgets the job: the next call starts the
transfer asked, the agent knowing what the first one wrote (after a context compaction, for one).
Paths are cleaned as a call is read, the remote one lexically when ratd takes it, absolute or
starting with `~/` (`path.Clean`, `~/` kept), a relative one sent as it is for ratd to refuse: its
spellings with a doubled slash, a dot or a parent make one job, but `~/x` and the absolute path it
stands for stay two, as do two paths through a link of ratd's machine, which rat can not resolve,
and one remote path on two servers, two files an upload reaches in two jobs. A destination naming a
directory by its form (a final slash, or `.` or `..` as its last part) is refused before any
request, as ratd refuses one, rather than cleaned into the name of a file. Canceling a call (the
harness giving up on it) ends its wait, not the transfer. `cancel` with the same paths, and the same
server, stops it, leaving the destination as it was, decided at one point: before the last chunk of
an upload (past it, ratd may be writing the file, and the call tells its answer, or that it was
lost, the file possibly written), before a download is put in place. An upload with `in_place`
writes into the file it replaces (see In place in the README of ratd): a cut or a cancel may then
leave it partly written, which rat tells, not knowing whether ratd found the file to write into, a
missing one being created all or nothing. Written in place into the very file uploaded, rat and ratd
sharing a machine, a file would be emptied as it is read, lost but for its first bytes: the
description of `in_place` warns against it. Rejected: detecting it, which rat could only do by the
path, wrongly through a tunnel showing a remote ratd on a loopback address, the same paths on both
machines. Rejected: comparing the options of a call with those of its job, which makes the answer
depend on both and on the state of the job (the call refused while the job runs, joined once it
wrote its file, or the job forgotten for the copy asked to start, its outcome never told): a case
analysis an agent can not foresee from its call, to save it a call or two. Rejected: job
identifiers, with tools to wait for, list and cancel jobs, which a context compaction loses, more
tools for small models to juggle; a parameter for the wait, or a size choosing between waiting and a
job, the speed of the link being unknown; MCP tasks (experimental in protocol 2025-11-25, an
extension from 2026-07-28 on, unknown to the SDK), which harnesses would have to support, and which
could only add to this, never replace it.

**One file, one job.** The jobs are found by their paths, as strings, and two strings are not two
files: `out.bin` and `Out.bin` are one file on a file system that folds case, `café.bin` written
two ways one file on one that folds Unicode normalisation, and `real/out.bin` and `link/out.bin`
one file wherever a directory of the path is a symbolic link, which rat follows on purpose. Two
calls reaching one file were therefore two jobs: both ran, one copy was lost and both calls were
told done, and a portal's pipe was called a leftover to be removed by hand while it was the agent's
own live pipe. Nothing rat can compute tells those pairs apart — folding case in the keys would be
one line and wrong on Linux, where `out.bin` and `Out.bin` are two files and two honest jobs would
start refusing each other — so the file system is asked instead: a job takes a claim, which is a
file the file system answers for, and a job arriving looks its own path up and finds the claim of
whoever holds that file, under whatever name. A download claims its destination before its first
byte, a portal its pipe, and a plain upload claims nothing: it reads its source, which its own open
holds, so one local file goes to two servers in two jobs and both arrive. What is refused is a job
that would create or replace a file another job holds or reads, told which of the agent's own calls
to wait for or to cancel. Each claim is held open by a descriptor of its own, so that a file given
the numbers of a file deleted underneath can not pass for it: the transfers directory is shared with
the commands of agents by design, and the rename ending a download recognises its own claim by that
identity, where remembering the numbers alone would rename over a stranger. Rejected: an empty
regular file for a download's claim, which an upload at that destination would read, told "created"
after sending nothing; and a Unix socket, which macOS can not open at all.

**A name the directory does not hold.** A transfer meeting a file the directory of its local path
holds under another name — `out.bin` where the call said `Out.bin` — is refused, told that name and
asked to call again with it: every sentence rat could tell about the name given, that the file
exists, that it is not a regular file, that `overwrite` would replace it, would be about a spelling
nothing there answers to: before this, an agent asking for `Out.bin` with overwrite was told it
replaced, with `out.bin` on disk and no `Out.bin` at all. `Lstat` can not answer the question,
returning the name it was asked for, so the directory is read, and only by a refusal. Only the last
part of the path is compared: a directory spelled otherwise is followed by the system, and nothing
tells the agent.

**The local side mirrors ratd's.** A download goes to a temporary file next to its destination,
renamed over the destination once complete, the file replaced keeping its mode; missing directories
are created, and named, and the destination looked at again once they are there, whoever created
them, before any byte is written: under a directory missing, the look made before the request could
not tell a name too long. The destination is claimed before that first byte (see One file, one job),
and the rename at the end replaces the claim rat took: where the name was free the claim is a
symbolic link naming itself, and replacing it fills a name that was free, the download told
"created" with the bits of the remote file and neither the permissions sentence nor the special-bits
note. On a file system that holds no such link (FAT refuses one, as it refuses a pipe), no claim is
taken and the placing is the one of before there were claims: the temporary file linked under the
name of the destination without overwrite, which fails if a file appeared meanwhile, renamed over
the file it replaces with overwrite. A download failing once some were created, creating them
included, names them too, leaving them; an upload cut or canceled can not name those ratd created,
its answer never read. A symbolic link at the end of a local path is refused, whatever it leads to,
telling the path to use when it leads to a file under the directory: rat looks at the file
(`Lstat`), opens it, then checks the file it opened is the one it looked at, a check `O_NOFOLLOW`
would not replace (Windows lacks it, and a file renamed over the one looked at is no link). An
upload is stamped when opened and once read (`connect.Upload`): a file changing meanwhile fails the
transfer, ratd writing nothing, or part of it in place. A replaced file keeping permissions other
than those of its source is told, as an agent setting overwrite may expect a chmod in the same call,
but on Windows, whose files have no permission bits (Go shows 0666, or 0444 for a read-only file):
almost every replace would tell it. A read-only file there is not replaced, `os.Rename`
(`MoveFileEx`) being denied it, as Windows does: the agent is told so, rather than access denied.

**A pipe at the local end.** With `local_pipe`, the local end of a transfer is a named pipe rat
makes (package `pipe`) at the local path, within the transfers directory as any local path, where
nothing may be: a portal, whose promises and limits are those of ratd's README (What a portal
promises), rat keeping the half that needs the machine of the harness. That path is not scoped per
server either, so a portal whose local path another portal already has its pipe at is refused, told
which server holds that portal and between which paths: the pipe of neither, rather than a transfer
of neither. A download writes what comes into the pipe, for a command of the agent to read; an
upload sends what a command writes into it, a stream without a size. With `remote_pipe` too, ratd
makes a pipe of its own and the stream goes from a command to a command; without it, the remote end
is a file, and ratd serves a plain transfer, knowing of no portal: such a portal is its rat's
alone, which no other rat closes and a rat started again does not find. A portal is a job as any
transfer, found by its paths and its server, with two differences. Its first answer is "ready",
told once every pipe exists and before anything flowed, the call not waiting for a command, which
the agent starts once told. And a portal whose link was cut while a command reads its local pipe
has not ended: it is broken, its pipe deleted and its end kept open, as an end of input would tell
that command a stream cut short was whole; where that deletion was refused, the answer of the job
and rat's log say so; every call tells it broken, until `cancel` closes it.
Stopping, rat closes its side and deletes its pipes, never waiting for a command; a deletion the
system refuses is named in its log, a stop having nobody to answer. Windows has no
such pipe in its file system: `local_pipe` is refused there, before anything is made or asked
(`localpipe_other.go`). The order in which each kind of portal makes, opens and packs up is in
`localpipe_unix.go`.

**The texts of ratd name the tools.** The descriptions of `write_file` and `read_file`, and the
instructions, point a file the agent only moves to "a tool copying files by path if you have
one": ratd can not know whether its client offers one. rat, offering its transfers, puts in place
of each such sentence one naming its tools ("use upload_file"). The relay replaces them in the
answers carrying them (`initialize`, `server/discover` from protocol 2026-07-28 on, `tools/list`):
found as they are, none of their characters being one JSON escapes, the rest of the answer left
untouched. The bridge serves its instructions and the descriptions of the nine tools from its own
release, no answer of a server carrying them, and replaces them there, as it starts: an agent of
the file mode reading `write_file` is pointed at the two tools too. What it passes on of a server
is the instructions `list_servers` returns, where the generic sentence is left as that server
wrote it, true of an agent that has such a tool. The sentences are declared in package
`cmd/ratd/tools` with both sides; a ratd of another version, whose sentences differ, keeps its
generic ones, still true. Rejected: ratd naming the tools of rat conditionally, which a harness
connected directly never has; rat rewriting the texts of ratd freely, which a sentence changed
between versions would silently miss; a header telling ratd that rat offers its transfers, for
ratd to write its texts accordingly, a header of rat's own on `/mcp`.

## Errors

- **Tool and protocol errors** come from ratd, relayed untouched, whatever the HTTP status: an
  answer that is a JSON-RPC response to the call (ratd or its SDK refusing it, with a 4xx) is
  the answer.
- **The file transfers** refused or failing are tool results marked as errors, with a sentence
  for the agent: ratd's, relayed, or rat's (the local side, a ratd older than the transfers,
  ratd unreachable, told as for a call; or the transfer cut once ratd answered, told so with the
  reason the system gave, which `connect.ErrCut` tells apart; or an upload whose answer was lost
  once all of it was sent, told possibly written, or partly when written in place, which
  `connect.ErrAnswerLost` tells apart).
- **Transport failures**: no JSON-RPC response exists, while the harness waits for one matching
  its request. rat answers with a JSON-RPC error of its own, code -32050 (in the range JSON-RPC
  leaves to implementations, apart from the codes of MCP and its SDKs), telling what failed:
  - `ratd unreachable at HOST:PORT: connection refused` (the reason of the system), `ratd
    unreachable at HOST:PORT through the proxy http://proxy:3128 (from the environment):
    Forbidden` when a proxy is on the way;
  - `ratd at HOST:PORT refused the TLS handshake: remote error: tls: unknown certificate
    authority. Check the bundle with rat-tool check.`, or `rat refused the certificate of ratd
    at HOST:PORT: …` when the server is not of the bundle;
  - `ratd at HOST:PORT did not answer within 30s`;
  - `rat refused to reach ratd at HOST:PORT: certificate revoked: the CRL of the CA, fetched
    from …, revokes the certificate of …` (of ratd, or of rat itself), or `…: no valid CRL of the
    CA: …`;
  - `ratd at HOST:PORT answered HTTP 502: …` (the first line of the body), as ratd tells a client
    revoked (403) or that it has no valid CRL (503);
  - `ratd at HOST:PORT sent an invalid response: …`.

  A notification has no identifier to answer: its failure is only logged.
- **Lines it can not relay**: not JSON (-32700, `invalid JSON-RPC message: …`), a request whose
  identifier is not one of JSON-RPC (-32600, the same text), over 16 MiB (-32050, `message over
  16 MiB, not relayed`), answered with a null identifier. rat reads on.
- **Its own failures at startup**: stderr, then exit.

Nothing is retried: the harness, or the agent, decides. A request gets 30 seconds, above the 10
ratd gives a tool call, so that a connection hanging is cut rather than waited for. A call of
`wait_window` gets what it waits on top of it, read from its arguments (`tools.Wait`).

## Logs

`log/slog`, text handler, on stderr, which harnesses keep: startup (version, server, tenant,
session, bundle expiry, the address of the CRL or none, the proxy or none, the transfers directory
or none), each newer CRL, a fetch of the CRL failing (a warning, with when the CRL held goes stale),
a renewal of its certificate (a warning when its key changed) and files refused (see Renewal in
`mtls/README.md`), relay failures (the method and identifier, the error), expiry warnings, the stop
and its reason, and one line per file transfer once ended (the direction, the local and remote
paths, the outcome, the bytes moved, the duration, and its server with `--servers`). At debug level,
one line per message (method, identifier, HTTP status, duration), and each call canceled. Never the
content of a message, nor of a file.

With `--servers`, the startup lines are one per server (its name, address, tenant, session, bundle
expiry, the address of its CRL or none, the proxy or none), a warning naming each server whose
bundle did not load, and one line for the run (version, the file, how many servers it names, how
many loaded, and the transfers directory or none). The lines of each bundle while rat runs (a
renewal, the CRL, an expiry warning) name their server, and so does the line of each file transfer:
one transfers directory serves every server, so two jobs of two servers may hold the same two paths,
their lines then differing in nothing else. The warnings a transfer logs on its way name a path and
an error and no server (a temporary file or a claim not removed, a file a claim could not hold open,
a pipe not deleted or not reached): attributing one to a server means joining it with the "transfer"
or "portal broken" line of that job. The lines of the MCP library are kept to its warnings and
errors unless rat logs at debug level: they are noise next to rat's own.
