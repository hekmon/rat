// Rat is the stdio bridge of rat: a stdio MCP server, started by a harness, reaching ratd over
// HTTP with mutual TLS. It serves the harnesses that can not present a client certificate when
// they configure an HTTP MCP server, which is most of them, while all of them can start a stdio
// one. The design decisions, and the alternatives they rejected, are described in the README of
// this command.
//
// It has two modes, chosen by how it is started, and nothing else: with --server and --bundle it
// reaches one ratd, relaying every message to it; with --servers, a file naming several servers,
// it reaches each of them, answering the handshake and the tool list itself. ratd is the same
// server in both.
//
// # Relay
//
// With --server and --bundle, rat relays JSON-RPC messages as they are, in both directions, never
// decoding one to encode it again (an answer spanning lines is compacted, and see File transfers
// for what it adds), presenting the certificate of the client directory it is given, which names
// its session. It reads inside messages only to prepare the HTTP requests: the protocol version
// (carried by each request from protocol 2026-07-28 on, negotiated by initialize before), the
// headers the transport derives from a request, and cancellations, which end the request of the
// call they name. It keeps no other state and holds no terminal: persistence stays in ratd, and a
// ratd restart only fails the requests sent meanwhile.
//
// # Several servers
//
// With --servers, rat is the bridge of every server the file names: the nine tools of ratd, each
// taking one argument more naming the server to act on, and list_servers of its own; with
// --transfers-dir, its two file transfers as well, taking that argument too. One rat per
// machine would repeat the same nine tool definitions in the context of a model, machine after
// machine, where only the machine to act on differs.
//
// It answers the handshake and the tool list itself, with the MCP library, which is what answers
// the same messages inside ratd: a new protocol version then arrives with an upgrade of it, rather
// than written by hand. The definitions it serves are its own release's, and depend on no server:
// with several servers one is always down or of another version, and a tool list that changed with
// them would make an agent's tools come and go. The facts of each machine reach the agent through
// list_servers instead, which tells which servers answer and gives for each what the ratd of that
// machine says of itself.
//
// Every request it sends carries the latest protocol version it knows, and no initialize: every
// released ratd serves a call at that version with no handshake, and one version in every request
// lets a rat age past the servers it reaches. A server that does not accept it refuses the call,
// and rat tells so.
//
// rat keeps nothing of a server between two calls: no tool list, no instructions, no version. It
// costs a request per server at each list_servers, and it is what lets a server repaired be seen
// without starting rat again.
//
// A call rat can not send, and a call a server refused, are answered in a tool result marked as an
// error: a tool result reaches the agent, which can then call list_servers or name another server,
// where a protocol error is the harness's to read. A call naming no server, and one naming a server
// the file does not hold, are answered with the names rat reaches; the three others name the server
// of the call alone — not loaded, not reached, or refusing the call — and each says what to do
// about that one state: a server not loaded runs nothing until whoever runs the bridge fixes it and
// starts it again, a server not reached is told with the reason it could not be, and a server
// refusing the call points at list_servers, which tells the version it runs.
//
// # File transfers
//
// With --transfers-dir, rat also adds what needs the machine of the harness, which ratd can not
// reach: upload_file and download_file, which copy files by path between that directory and the
// machine of a ratd, their bytes never reaching a model. In the relay, rat adds them to the tool
// list ratd answers; in the bridge, it serves them in its own list, each of their calls naming the
// server it copies to or from, as every other call does there. It answers their calls itself, over
// the transfer endpoints of ratd (package connect), and names them in the copy hints of the texts
// of ratd: in the answers the relay passes on, and in the instructions and tool descriptions the
// bridge serves of its own. A transfer outlasting a call goes on as a job, found again by its
// paths and its server. An end of a transfer may be a named pipe, a portal: one ratd makes on its
// machine (remote_pipe), one rat makes in its directory (local_pipe, not on Windows), or both. The
// directory is one for every server: a local path names one file, and a transfer of one server is
// refused the destination or the pipe a transfer of another holds there. Without the directory,
// rat relays or bridges alone.
//
// # Errors
//
// Tool and protocol errors come from ratd and are relayed untouched. When ratd can not be reached
// (down, TLS refused, not answering, an HTTP error), rat answers the pending request with a
// JSON-RPC error of its own (code -32050), so that the harness does not wait forever, and logs the
// details on its stderr; with several servers, the same sentence is the reason inside a tool
// result, that server being one among others. Its own failures at startup (flags, the file,
// bundle) are written on stderr before it exits, a bundle that does not load failing its server
// alone when the file names several.
package main
