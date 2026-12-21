// Rat-tool is the utility of rat: it holds every secondary feature, so that ratd keeps a single
// mode, and rat the two it is started with. The design decisions, and the alternatives they
// rejected, are described in the README of this command.
//
// # Bundles
//
// It generates the mTLS bundle of a tenant (package mtls): a CA, a server certificate naming the
// tenant, a client certificate per named client, each naming its session. It inspects bundle
// directories offline, with the checks ratd and rat run at startup, and tells whether several
// directories belong to the same bundle.
//
// # Check
//
// It checks a running ratd from a client directory, step by step, as a harness would reach it:
// files, network, TLS, MCP initialization, tools. It calls no tool, leaving nothing behind on the
// server. Given a file naming several servers (package internal/servers), it checks each of them
// in turn, as alone, going on after a failure, and warns when a ratd runs a version other than its
// own.
//
// What it shows and did not write itself (what a server tells, an error, a name in a certificate,
// a path) is written as received when it is valid UTF-8 and printable, and quoted as Go quotes a
// string otherwise, word by word in the instructions and the tools, which are wrapped: no server
// can write a line that reads as rat-tool's, nor reach the terminal with an escape sequence. The
// line telling the error of a command follows the same rule.
package main
