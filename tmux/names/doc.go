// Package names holds the naming rule of rat: tenants, sessions and windows are plain names, made
// of letters, digits, '_' and '-', up to 32 characters. The rule comes from tmux, where the names
// end up:
//
//   - a tenant names a tmux socket (rat-<tenant>), where '/' or ".." would move the socket out of
//     the private directory of tmux, and whose path is bounded (104 bytes on macOS, 108 on Linux);
//   - session and window names end up in tmux targets, where ':' and '.' separate the session,
//     window and pane parts, and a leading '=' asks for an exact match: any of them in a name
//     would change what it targets. A window name is not made of digits only either
//     (CheckWindow): tmux reads the window part of a target as an index first, even after '='.
//     A session name is not the name tmux gives a client either (CheckSession: client-<pid>, a
//     terminal such as tty1 or console): when no session has the name, tmux reaches the session
//     of that client, even after '='.
//
// It is a package of its own so that packages naming tenants and sessions without driving tmux
// apply the same rule without depending on the controller: package mtls, whose certificates
// carry these names, and whose clients (the rat bridge) run where tmux is not needed; and package
// internal/servers, whose file names the servers a client reaches by plain names too, for one rule
// in the project. The tmux
// pitfalls behind the rule are described in the README of package tmux.
package names
