// Package flags holds the command line flags of the clients of ratd: the ratd to reach and the
// client directory to present to it. They are declared once, for rat and rat-tool check, so that a
// harness command line is checked by copying them from it, with the same names and the same checks.
// The server has no default, as which machine to reach is the whole point of the configuration.
//
// rat-tool check also takes --servers, the path of a file naming several servers (package
// internal/servers), in place of --server and --bundle: one way of naming servers per command line
// (CheckFlags, ForCheck). rat takes --server and --bundle only (Flags), unchanged until --servers
// has a meaning there.
//
// Internal: package connect, which programs outside rat import, gets no dependency on the command
// line library.
package flags

import (
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/hekmon/rat/connect"

	"github.com/urfave/cli/v3"
)

// Names of the flags.
const (
	ServerFlag  = "server"
	BundleFlag  = "bundle"
	ServersFlag = "servers"
)

// ErrCombination is returned for flags of rat-tool check that do not go together.
var ErrCombination = errors.New("invalid combination of flags")

// Flags returns the flags naming the ratd to reach and the client directory to present to it,
// both required. A server address that is not HOST:PORT fails parsing.
func Flags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:      ServerFlag,
			OnlyOnce:  true,
			Aliases:   []string{"s"},
			Usage:     "the address of ratd, HOST:PORT (an IPv6 address between brackets)",
			Required:  true,
			Validator: checkServer,
		},
		&cli.StringFlag{
			Name:     BundleFlag,
			OnlyOnce: true,
			Aliases:  []string{"b"},
			Usage:    "the client directory of a bundle, which names the session (clients/NAME, from rat-tool bundle generate)",
			Required: true,
		},
	}
}

// CheckAddress returns an error for an address --server refuses, by the same code: a file naming
// servers holds addresses as --server does, refused alike.
func CheckAddress(address string) error {
	return checkServer(address)
}

// checkServer refuses a server address that is not HOST:PORT, with a host and a port number.
func checkServer(server string) error {
	host, port, err := net.SplitHostPort(server)
	if err == nil && host == "" {
		err = fmt.Errorf("missing host")
	}
	if err == nil {
		if number, parseErr := strconv.ParseUint(port, 10, 16); parseErr != nil || number == 0 {
			err = fmt.Errorf("invalid port %q", port)
		}
	}
	if err != nil {
		return fmt.Errorf("invalid server %q, expected HOST:PORT (ratd listens on port %s by default): %w", server,
			connect.DefaultPort, err)
	}
	return nil
}

// Target is a ratd to reach, and the client directory to present to it.
type Target struct {
	// Server is the address of ratd, HOST:PORT.
	Server string
	// Bundle is the client directory of a bundle, which names the session.
	Bundle string
}

// FromCommand returns the target named by the flags of cmd, checked while parsing them.
func FromCommand(cmd *cli.Command) Target {
	return Target{Server: cmd.String(ServerFlag), Bundle: cmd.String(BundleFlag)}
}

// CheckFlags returns the flags of rat-tool check: those of Flags, but neither required, and
// --servers, the path of a file naming several servers. Which of them go together is the rule of
// ForCheck, as the command line library can not tell that two flags are required together, but
// only when a third one is not given.
//
// The flags of Flags are taken from it rather than declared again: rat and rat-tool check name a
// ratd with the same flags, and a harness command line is checked by copying them.
func CheckFlags() []cli.Flag {
	checkFlags := Flags()
	for _, flag := range checkFlags {
		// Flags returns new flags at each call: the flags of rat stay required
		if stringFlag, ok := flag.(*cli.StringFlag); ok {
			stringFlag.Required = false
		}
	}
	return append(checkFlags, &cli.StringFlag{
		Name:     ServersFlag,
		OnlyOnce: true,
		Usage:    "the path of a file naming several servers, each checked in turn, in place of --server and --bundle",
	})
}

// ForCheck returns what the flags of CheckFlags, given to cmd, name: either the target of
// --server and --bundle, given together without --servers, and an empty file; or no target and
// the path --servers was given, alone. Any other combination returns an error wrapping
// ErrCombination: --servers with --server or --bundle (one way of naming servers per command
// line), none of the three, or one of --server and --bundle without the other. A flag counts as
// given when it is on the command line, whatever its value: the file is not read here.
func ForCheck(cmd *cli.Command) (*Target, string, error) {
	server, bundle, servers := cmd.IsSet(ServerFlag), cmd.IsSet(BundleFlag), cmd.IsSet(ServersFlag)
	switch {
	case servers && (server || bundle):
		return nil, "", fmt.Errorf("%w: --%s names the servers by itself, give it without --%s and --%s",
			ErrCombination, ServersFlag, ServerFlag, BundleFlag)
	case servers:
		return nil, cmd.String(ServersFlag), nil
	case server && bundle:
		target := FromCommand(cmd)
		return &target, "", nil
	case server || bundle:
		return nil, "", fmt.Errorf("%w: --%s and --%s go together", ErrCombination, ServerFlag, BundleFlag)
	default:
		return nil, "", fmt.Errorf("%w: give --%s and --%s, or --%s", ErrCombination, ServerFlag, BundleFlag, ServersFlag)
	}
}
