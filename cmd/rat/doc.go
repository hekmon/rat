// Rat is the stdio bridge of rat: a stdio MCP server, started by a harness, relaying every
// message to ratd over HTTP with mutual TLS. It serves the harnesses that can not present a client
// certificate when they configure an HTTP MCP server, which is most of them, while all of them
// can start a stdio one. The design decisions, and the alternatives they rejected, are described
// in the README of this command.
//
// # Relay
//
// Rat relays JSON-RPC messages as they are, in both directions, never decoding one to encode it
// again (an answer spanning lines is compacted, and see File transfers for what it adds),
// presenting the certificate of the client directory it is given, which names its session. It reads
// inside messages only to prepare the HTTP requests: the protocol version (carried by each request
// from protocol 2026-07-28 on, negotiated by initialize before), the headers the transport derives
// from a request, and cancellations, which end the request of the call they name. It keeps no other
// state and holds no terminal: persistence stays in ratd, and a ratd restart only fails the
// requests sent meanwhile.
//
// # File transfers
//
// With --transfers-dir, rat also adds what needs the machine of the harness, which ratd can not
// reach: upload_file and download_file, which copy files by path between that directory and the
// machine of ratd, their bytes never reaching a model. Rat adds them to the tool list of ratd, and
// answers their calls itself, over the transfer endpoints of ratd (package connect), naming them
// in the copy hints of the texts of ratd. A transfer outlasting a call goes on as a job, found
// again by its paths. An end of a transfer may be a named pipe, a portal: one ratd makes on its
// machine (remote_pipe), one rat makes in its directory (local_pipe, not on Windows), or both.
// Without the directory, rat relays alone.
//
// # Errors
//
// Tool and protocol errors come from ratd and are relayed untouched. When ratd can not be reached
// (down, TLS refused, not answering, an HTTP error), rat answers the pending request with a
// JSON-RPC error of its own (code -32050), so that the harness does not wait forever, and logs the
// details on its stderr. Its own failures at startup (flags, bundle) are written on stderr before
// it exits.
package main
