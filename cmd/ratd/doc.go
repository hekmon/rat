// Ratd is the MCP server of rat: a service giving agents persistent terminals on the machine it
// runs on, built on the tmux controller (package tmux). The design decisions, and the
// alternatives they rejected, are described in the README of this command.
//
// The controller is the low level: explicit, with no automatic behavior. Ratd is the high level,
// agent facing: it composes the controller primitives so that agents see as few concepts and
// tools as possible, and handles the plumbing for them.
//
// # Service
//
// One ratd process serves one tenant, named by its server certificate: it owns the tmux server of
// that tenant, and serves several MCP clients over the network (Streamable HTTP, stateless, JSON
// responses). Clients authenticate with a certificate, over mutual TLS (package mtls); harnesses
// that can not present one start rat, a stdio MCP server presenting it in their place, which
// relays every message to one ratd or, given a file naming several, answers the handshake and the
// tool list itself and sends each call to the server that call names. Each client works in
// its own tmux session, named by its certificate: agents never see sessions, and a client only
// reaches its own.
//
// # Tools
//
// Seven tools act on terminals: list_windows, create_window, close_window, send_text (pasted as a
// human pastes, then Enter if asked), send_keys (by their tmux names), read_window (the screen,
// with optional scrollback above it) and wait_window (until the command sent last finished). Two
// copy files to and from the machine, which ratd reads and writes itself: write_file and
// read_file. Sending returns at once: only wait_window waits for a command, when an agent has
// nothing else to do. What they send back is checked and bounded by the read budget. Missing tmux
// sessions are created on the fly, so an agent closing all its windows finds a fresh main.
//
// # File transfers
//
// Next to its MCP endpoint, ratd serves the file transfers behind the tools upload_file and
// download_file of rat, which copy files by path between the machine of a harness and this one,
// their bytes never going through MCP: an upload is the body of a POST to /upload, a download the
// body of the answer to a GET of /download, the path and the permission bits travelling in
// headers (package connect holds the contract). Both are all or nothing, but an upload asked in
// place (Rat-In-Place), which writes into the file it replaces; both refuse a symbolic link at the
// end of their path, and fail a file that changed while it was read (package internal/stamp).
// Asked with Rat-Pipe, the end of a transfer on this machine is a named pipe ratd makes (package
// internal/pipe), which makes it a portal: a stream to or from a command, copied as it comes,
// until its source ends or a DELETE of the same endpoints closes it.
//
// # tmux server
//
// Ratd takes its tenant by starting the tmux server before listening, keeps it running,
// restarting it when it dies on its own, and exits when that makes no sense: a first start
// failing, or a server dying repeatedly. Stopping ratd closes its endpoint, cutting the transfers
// under way, then stops every terminal, then closes the pipes of the portals it held for their
// commands.
package main
