// Package tools holds the definitions of the tools of ratd: their names, input types and JSON
// schemas, their descriptions and annotations ([Definitions]), and the copy hints of its texts
// with the sentences rat puts in their place ([CopyHints]). ratd registers its tools from these
// definitions, and rat reads the schemas to build the requests it relays: from protocol
// 2026-07-28 on, an argument whose schema carries an x-mcp-header annotation travels in an HTTP
// header as well (SEP-2243), which [ParamHeaders] computes. A rat and a ratd of the same version
// thus agree on the tools, without rat learning them from ratd (tools/list). The code of rat does
// not change with the tools, but a rat built with an older ratd does not know the annotations of
// newer tools.
//
// The descriptions are here, and not in ratd, so that rat can list the tools itself, from its own
// code: with several servers, a tool list must not depend on which of them answer. What a tool
// does stays in ratd: only what a client reads of it is here.
//
// A description depends on the machine of ratd: what holds in its terminals (as ratd checks them
// at startup), its read budget and the size of a screen. The package takes them as plain values
// ([Facts]), not as the types of ratd: it does not import the controller of tmux, which rat, run
// where tmux is not needed, has no use for. The read budget comes as the text ratd writes
// (64 KiB), so that a size is turned into text by one code only, which a second one would one day
// round differently. Nothing here finds the facts of a machine: they are ratd's.
//
// # The tools of the bridge
//
// [BridgeDefinitions] gives the ten tools rat serves when it is started with a file naming several
// servers, whatever else it was started with: the nine of ratd, each taking one argument more
// naming the server to act on ([ServerArgument]), and [ListServers], which rat answers itself.
// With a transfers directory it serves its own two file transfers there as well, which it builds
// and runs itself, taking that same argument ([AddServerArgument]). They are here rather than in
// cmd/rat because their descriptions reword ratd's for a machine the bridge does not know, and a
// sentence written in the same words on both sides is one string, reached from both, so that
// neither drifts from the other; a sentence the bridge says in other words is its own, free to
// drift. The annotations ([Annotations]) and the input schemas ([Schemas]) are written once, for
// both.
//
// The instructions ratd sends to its clients are not here: ratd alone writes them, and the
// instructions of the bridge are its own (cmd/rat), as a rat of several servers returns the
// instructions of each server as it is, never building them. Only the texts they share with a
// description are here ([PasteWarning], [InstructionsCopyHint]), one text reached from both.
//
// # The schemas
//
// The schemas are inferred from the types, as the MCP SDK infers them ([Schemas]), with the
// annotations added by hand: the jsonschema struct tag only carries descriptions. No tool
// annotates an argument yet. Two limits to know before annotating one, both of the Go SDK
// v1.8.0:
//
//   - an invalid annotation (not on a string, an integer nor a boolean, a header name out of the
//     HTTP token characters, a duplicate) makes the SDK client drop the tool from tools/list,
//     which the tests of ratd listing its tools catch;
//   - an annotated string argument must not be empty: the SDK client then sends an empty header,
//     which its server reads as missing, refusing the call.
package tools
