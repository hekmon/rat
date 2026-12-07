// Package servers reads the file naming several ratd servers: for each, a name, the address of
// ratd and the client directory of a bundle to present to it. rat-tool check reads it (--servers),
// checking every server it names; rat reads it too, and its tools reach every server it names.
//
// The file is TOML, each server a table under servers:
//
//	# the build machine
//	[servers.build]
//	address = "build.example.net:7281"
//	bundle = "bundles/build/clients/alice"
//
//	[servers.web]
//	address = "10.0.0.2:7281"
//	bundle = "/etc/rat/web/clients/alice"
//
// # Read strictly
//
// A file is read whole and refused whole: a typo must not silently drop a machine, and a reader can
// not tell what was meant. One top-level key, servers, holding at least one server; each server
// named by a plain name (package tmux/names: a name goes in sentences, and is one of the values
// the tools of rat accept for their server argument), holding exactly address and bundle, in lower
// case, both strings; address as the flag --server accepts it (internal/flags, by the same code);
// bundle not empty.
//
// TOML is what github.com/BurntSushi/toml decodes, rather than a version of the specification:
// the library reads TOML 1.1 with no switch for 1.0, and a definition the code can not keep is
// worse than one tied to a pinned library. How a file is spelled does not matter (table headers,
// inline tables, dotted or quoted keys, CRLF line ends, a UTF-8 byte order mark, which editors on
// Windows write). TOML refuses a key defined twice, where Go's JSON decoder silently keeps the
// last one: the mistake rat refuses for a flag given twice. And an admin can comment each
// machine. Rejected: JSON, and github.com/pelletier/go-toml/v2, which refuses the byte order mark
// and gives the order of keys only through a package it calls unstable.
//
// The library alone is not strict enough: it accepts an empty file and a missing key, and matches
// keys of a struct whatever their case, the last one silently winning (Address next to address).
// The file is therefore decoded into maps, which keep every key as spelled, and checked here.
//
// # Choices of the format
//
//   - [servers.NAME] rather than [NAME]: room for settings beside the servers later, without
//     breaking the files written now.
//   - address rather than server: in the tools of rat, server is the name of a server, and
//     one word must not mean both.
//   - A relative bundle is resolved against the directory of the file, as the path of the file was
//     given, its symbolic links not resolved: a directory holding the file and its bundles is
//     deployed as one unit. Relative to wherever a harness started rat would be a trap.
//   - The bundles are not looked at: a bundle that does not load is not a wrong file. In rat, one
//     bad bundle among several must not stop the others; rat-tool check is where a bad bundle is
//     loud, its Files step failing for that server.
//   - Servers come in name order, bytewise: the same on every run, as ratd orders its tools. A
//     file with several faults tells the first one in that order, rather than whichever a map
//     gives first.
//
// The permissions of the file are not checked: it holds no secret, the keys being in the bundles.
package servers
