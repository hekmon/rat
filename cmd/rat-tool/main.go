package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/hekmon/rat/internal/version"

	"github.com/urfave/cli/v3"
)

func main() {
	if err := command().Run(context.Background(), os.Args); err != nil {
		writeError(os.Stderr, err)
		os.Exit(1)
	}
}

// writeError writes to w the line telling the error a command of rat-tool returned: "rat-tool: "
// then its text, as shown writes it. Such a text may carry what rat-tool did not write (the path
// of a servers file, a value it holds), and a line end or an escape sequence in it would reach the
// terminal of the admin as in the output of a check. The text is shown whole, as one value.
func writeError(w io.Writer, err error) {
	fmt.Fprintln(w, "rat-tool:", shown(err.Error()))
}

// command returns the command line of rat-tool, a new one at each call: a command keeps the state
// of its last run.
func command() *cli.Command {
	return &cli.Command{
		Name:    "rat-tool",
		Usage:   "the utility of rat: certificate bundles, and checking a running ratd",
		Version: version.String(),
		Commands: []*cli.Command{
			bundleCommand(),
			checkCommand(),
		},
	}
}
