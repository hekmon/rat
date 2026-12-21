# rat-tool: design

This document explains why the utility is built the way it is: its commands, the decisions
behind them and the alternatives they rejected. What it is is described by its godoc (`doc.go`).

rat-tool holds every secondary feature, so that ratd keeps a single mode, and rat the two it is
started with: a service and a bridge are configured once and started by a supervisor or a harness,
where a utility is run by a human, command after command.

```
rat-tool bundle generate --tenant NAME --client NAME [--client NAME…] --output DIR
rat-tool bundle inspect DIR [DIR…]
rat-tool check --server HOST:PORT --bundle DIR
rat-tool check --servers FILE
```

## bundle generate

Generates the bundle of a tenant (see package `mtls`): the tenant and at least one client are
required, validated as tmux names (letters, digits, `_` and `-`, up to 32 characters), the client
names unique, and none of them a name tmux gives its own clients, whose session tmux would reach
instead: `client-` and digits, a name beginning with `tty`, `console`. It runs wherever the admin
trusts: nothing in a bundle is tied to the server nor to a client. The output directory must not
exist, as replacing a bundle silently breaks every client deployed with it: the error says so, and
how to regenerate (remove it, or choose another one). It prints the tenant, the directory of each
side and what it is for, the CA fingerprint and the expiry, and reminds to copy each directory to
its side only.

## bundle inspect

Offline, for each directory: the checks ratd and rat run at startup, one line per check until
one fails (`mtls.Checks`: files of a side, key readable by its owner only, key matching the
certificate, certificate signed by the CA, which signs no CA, of its role only, certificates
valid now, plain names, the server naming the tenant of its CA, a CRL distribution point over
http if any, of a CA signing CRLs), then which side it is (from its certificate), its name (the
tenant, or the client, which is its session), the CA fingerprint, where the CRL of its CA is
fetched from or that its certificate names none, the remaining validity, with a warning in its
last tenth. In those lines, a text that is not clean (a path in an error, the address of a CRL) is
quoted, as `check` quotes it (see below).

Given several directories, it tells whether they belong to the same bundle (the same CA): mixing
the files of two bundles is the likeliest mistake, and a handshake only reports it as an opaque
error.

Its exit code is not zero when a directory fails a check, or when the directories belong to
several bundles: checking that directories go together is what inspecting several is for, and
scripts rely on the exit code.

## check

Checks a running ratd from a client directory, with the flags naming ratd and the directory
(`--server`, `--bundle`), shared with rat (package `internal/flags`): a harness command line is
checked by copying those. Step by step, stopping at the first failure with a message proper to
that step:

1. **Files**: the checks of `bundle inspect`, and a client directory rather than the server's.
2. **Network**: the address answers (20 seconds at most, with the TLS step), as rat reaches it:
   through the proxy of the environment, if any (`HTTPS_PROXY`, `NO_PROXY`), which the step names,
   its password aside, when it passes as when it fails (a proxy refusing ratd only says
   `Forbidden`). A request of the transport of rat (`connect.HTTPClient`, but for its checks around
   a request, the TLS configuration checking the CRL during the handshake) does this step and the
   next, on a single connection: one closed without a handshake would show in the logs of ratd as a
   refused one. Rather than a connection of its own: the step would pass where rat fails, going
   through a proxy, which only the MCP step would go through.
3. **TLS**: the handshake, and when it fails, why. It reports the tenant, from the server
   certificate, and the session, from the client certificate. In TLS 1.3, a client completes its
   handshake before the server has checked its certificate: a refusal only shows on the first read,
   of the answer to the request (any status will do). A refusal by ratd is explained from its alert
   (see package `mtls`): a certificate of another bundle of the tenant, of another tenant, of
   another role, expired. A refusal by ratd checking the CRL of its CA comes as an answer (403,
   503), whose body is told. A server refused by this client is told as package `mtls` tells it, the
   CRL of its CA included.
4. **MCP**: the client of the Go SDK connects (initialize, or discover from protocol 2026-07-28
   on), through `connect.Transport`, then shows the server information, the protocol version,
   and the instructions, which carry the bracketed paste warning when ratd has one: a human sees
   it too.
5. **Tools**: their names and descriptions.

```
Files: clients/alice
  ok    files of a side
  …
  client alice of tenant prod, working in session alice
Network
  ok    host:7281 answers (TCP, 3 ms)
TLS
  ok    ratd serves tenant prod, and accepts this client as session alice
MCP
  ok    ratd v1.2.0, "rat prod on host", protocol 2026-07-28
  instructions:
    rat gives you persistent terminals on host: …
Tools
  ok    9 tools
    list_windows: List your terminals: …
ratd at host:7281 serves this client.
```

Among its own words, it writes texts it did not write: what the server tells (its name, version,
instructions, the names and descriptions of its tools), the message of an error, the body of a
refusal, the reason a proxy or the server of a CRL gives, a name or the address of a CRL in a
certificate, a path, an address. A text that is clean (valid UTF-8, every character one Go's
`strconv.IsPrint` accepts, the space included) is written as received. One that is not is written
quoted, as Go quotes a string (`"v\nServer x"`, `"v\x1b[2K"`, `"v\u202ew"`), exact, where it
stood, its step passing or failing as it would: a line end, a carriage return, an escape sequence,
a bidirectional mark or bytes that are not UTF-8 can not write a line that reads as rat-tool's,
nor reach the terminal. An error is quoted whole, the words of the package that composed it
included. The instructions and the line of each tool are wrapped: there the rule applies word by
word, each word counted as written, the colon after the name of a tool quoted with the last word of
the name, so that one odd character does not hide a paragraph meant to be read. The line
`rat-tool: …` telling the error of any command follows the same rule.

Quoted rather than refused: the values of a failing step can only be shown, and one rule covers
those of a step passing too; whether a server serves the client stays a matter of its certificate
and its answers. Quoted rather than stripped: the value stays exact, to be looked for where it
came from. Every source alike, the admin's own paths and addresses included: telling sources apart
would be a classification to keep right, and a path copied from elsewhere is not always the
admin's own. Stricter than control characters alone: a bidirectional or zero-width mark, or a
no-break space, misleads a human reading the output as much. A clean text is never quoted: the
check of a ratd writes what it wrote before, for the scripts and people reading it. No size is
bounded: a flood is seen for what it is.

It calls no tool: listing windows, for instance, would create the session. Its exit code is not
zero on failure, for scripts. It warns in the last tenth of the validity, a year for a bundle
(see Expiry in `mtls/README.md`).

It is written with the `Client` of the Go SDK and package `connect`, as a harness author would:
it checks that ratd stays a standard MCP server, where rat talks to ratd through a relay of its
own (see the README of `cmd/rat`).

Rejected: a `--check` mode in rat, which would test the configuration actually used by the
harness, but add a third way of starting it, next to the two that choose its mode, and one that
does not serve its harness at all. Sharing the flags gets the same result.

### Several servers

`--servers FILE` names the servers in a file instead, each with the address of its ratd and the
client directory to present to it, and checks every one of them:

```toml
# the build machine
[servers.build]
address = "build.example.net:7281"
bundle = "bundles/build/clients/alice"

[servers.web]
address = "10.0.0.2:7281"
bundle = '/etc/rat/web/clients/alice'
```

Each name is a plain name, as tenants and sessions are (letters, digits, `_` and `-`, up to 32
characters); `address` is what `--server` accepts; `bundle` is a client directory, a relative one
taken from the directory of the file, so that a directory holding the file and its bundles is
deployed as one unit. A Windows path is written between single quotes, as TOML takes it as
written (`'C:\Users\me\rat\clients\alice'`): between double quotes, a backslash starts an escape,
and the path is refused, or read with a character it did not mean. The file is read strictly,
and refused whole, before any server is reached: a key misspelled, in another case, or missing, a
key or a server written twice, a server without a plain name; the error names the file, and the
line, or the server and the key at fault. A client directory that does not load is not a mistake
of the file: the Files step of its server fails.

rat takes `--servers` too. A harness command line holds either `--server` and `--bundle`, or
`--servers`, each of them checked by copying it. `--servers` goes alone, without `--server` nor
`--bundle`: one way of naming servers per command line.

The servers are checked one after another, in name order, each as it is checked alone, after
the line `Server NAME`, an empty line between two of them. A server failing does not stop the
next ones: the admin sees every problem in one run. When the MCP step of a server finds its ratd
telling a version other than rat-tool's, a warning says so before the Tools step, without
failing the check: rat lists the tools of its own release whatever each ratd runs. With the
file above in `/etc/rat`:

```
Server build
Files: /etc/rat/bundles/build/clients/alice
  …
ratd at build.example.net:7281 serves this client.

Server web
Files: /etc/rat/web/clients/alice
  …
MCP
  ok    ratd v0.3.0, "rat prod on web", protocol 2026-07-28
  instructions:
    …
  WARNING: ratd is version "v0.3.0", this rat-tool "v0.4.0"
Tools
  …
ratd at 10.0.0.2:7281 serves this client.
```

The exit code is not zero when a server failed its check, the error naming each with its failing
step: `2 of 5 servers failed their check: build (Network), web (TLS)`. The check of a single
server prints no version warning, its output unchanged for the scripts reading it.

Rejected: an option checking one name of the file, which `--server` and `--bundle` already do;
JSON for the file, whose Go decoder silently keeps the last of a key written twice.

A peer answering the MCP handshake without its server information (its name and version) fails
the MCP step, with either form: the Go SDK accepts such an answer, and one peer must not end a
check of several servers.

## Later

- **config**: prints the configuration snippet of a harness for a client directory (the
  `mcpServers` entry starting rat with its flags), and the full URL for harnesses connecting
  directly: the harness would run exactly what the tool wrote.
