package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/mtls"
	"github.com/hekmon/rat/tmux"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// record asks the tests of the record to write it rather than compare with it:
// go test ./cmd/ratd -run 'TestToolListRecorded|TestInstructionsRecorded' -record. The record is
// what ratd serves for every machine it may meet, written once from a known commit: the tests
// comparing with it tell whether a change of the code changed one byte of what clients receive.
// Writing it again from changed code would only record the change.
var record = flag.Bool("record", false, "write the record of the tool lists and instructions instead of comparing")

// recordDir holds the record: the tool lists in tools/, the instructions in instructions/.
const recordDir = "testdata"

// instructionsHost replaces in the recorded instructions the name of the host they were recorded
// on, which every machine names its own way.
const instructionsHost = "HOST"

// instructionsStart is what the instructions say before the name of the host.
const instructionsStart = "rat gives you persistent terminals on "

// recordedBudgets are the read budgets of the record, with the name of their files: the default,
// and one whose text takes another unit.
var recordedBudgets = []struct {
	bytes int
	name  string
}{{defaultReadBudget, "64KiB"}, {1024 * 1024, "1MiB"}}

// checkResults returns the sixteen values of the check of the terminals, each with the name of its
// files in the record: the results holding, joined by '_', or none.
func checkResults() map[string]tmux.TerminalsCheck {
	results := make(map[string]tmux.TerminalsCheck, 16)
	for bits := range 16 {
		check := tmux.TerminalsCheck{BracketedPaste: bits&1 != 0, Prompts: bits&2 != 0, Statuses: bits&4 != 0,
			Pipelines: bits&8 != 0}
		var holding []string
		for _, result := range []struct {
			holds bool
			name  string
		}{{check.BracketedPaste, "BracketedPaste"}, {check.Prompts, "Prompts"}, {check.Statuses, "Statuses"},
			{check.Pipelines, "Pipelines"}} {
			if result.holds {
				holding = append(holding, result.name)
			}
		}
		name := strings.Join(holding, "_")
		if name == "" {
			name = "none"
		}
		results[name] = check
	}
	return results
}

// requireNoMCPGODEBUG fails the test when MCPGODEBUG is set: the MCP library reads it when the
// program starts, and some of its values change the bytes of a tool list (hintomitempty=1 leaves
// out the hints that are false), which the record holds without it.
func requireNoMCPGODEBUG(t *testing.T) {
	t.Helper()
	if value, set := os.LookupEnv("MCPGODEBUG"); set {
		t.Fatalf("MCPGODEBUG must be unset to compare with the record, which it changes: set to %q", value)
	}
}

// recordDaemon returns ratd as the tests make it, for terminals and readBudget. Its terminals are
// not started: listing tools and initializing call no tmux.
func recordDaemon(t *testing.T, terminals tmux.TerminalsCheck, readBudget int) *daemon {
	t.Helper()
	controller, err := tmux.New("test-ratd-record")
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDaemon(slog.New(slog.DiscardHandler), &mtls.Side{Tenant: "t"}, controller, terminals, readBudget)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// served returns the tool list of server, the value of tools in its answer to tools/list as the
// bytes it wrote, and its instructions, asked by a client of the MCP library over its in-memory
// transport.
func served(t *testing.T, server *mcp.Server) ([]byte, string) {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	transport := &resultTransport{Transport: clientTransport}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err = session.ListTools(ctx, nil); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err = json.Unmarshal(transport.last(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Tools, session.InitializeResult().Instructions
}

// resultTransport is a client transport keeping the result of the last answer it read, as the
// bytes the server wrote: a client decodes it, losing them.
type resultTransport struct {
	mcp.Transport
	conn *resultConn
}

func (t *resultTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.conn = &resultConn{Connection: conn}
	return t.conn, nil
}

// last returns the result of the last answer read.
func (t *resultTransport) last() []byte {
	t.conn.mu.Lock()
	defer t.conn.mu.Unlock()
	return t.conn.result
}

type resultConn struct {
	mcp.Connection
	mu     sync.Mutex
	result []byte
}

func (c *resultConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if response, ok := msg.(*jsonrpc.Response); ok && err == nil {
		c.mu.Lock()
		c.result = bytes.Clone(response.Result)
		c.mu.Unlock()
	}
	return msg, err
}

// compareRecord compares got with the file of the record at path, or writes it there when asked
// (-record).
func compareRecord(t *testing.T, path string, got []byte) {
	t.Helper()
	path = filepath.Join(recordDir, path)
	if *record {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	expectRecord(t, path, got)
}

// expectRecord fails the test unless got holds the bytes of the file of the record at path.
func expectRecord(t *testing.T, path string, got []byte) {
	t.Helper()
	expected, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, expected) {
		t.Errorf("%s: not the bytes of the record\ngot:      %s\nexpected: %s", path, got, expected)
	}
}

// TestToolListRecorded guards that the tool list ratd serves is, byte for byte, the one of the
// record, for each value of the check of the terminals and for two read budgets: whatever its
// machine, clients receive the same names, descriptions, annotations and schemas as when the
// record was written. With -record, it writes the record instead.
func TestToolListRecorded(t *testing.T) {
	requireNoMCPGODEBUG(t)
	for name, check := range checkResults() {
		for _, budget := range recordedBudgets {
			list, _ := served(t, recordDaemon(t, check, budget.bytes).newServer(toolsSession, toolsRemote))
			compareRecord(t, filepath.Join("tools", name+"."+budget.name+".json"), list)
		}
	}
}

// TestInstructionsRecorded guards that the instructions ratd sends are, byte for byte, those of
// the record for each value of the check of the terminals, the name of the host aside: the record
// holds HOST where the instructions name the machine, which they name as os.Hostname does. With
// -record, it writes the record instead.
func TestInstructionsRecorded(t *testing.T) {
	requireNoMCPGODEBUG(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for name, check := range checkResults() {
		_, instructions := served(t, recordDaemon(t, check, defaultReadBudget).newServer(toolsSession, toolsRemote))
		path := filepath.Join("instructions", name+".txt")
		if *record {
			rest, found := strings.CutPrefix(instructions, instructionsStart+host)
			if !found {
				t.Fatalf("expected the instructions to start with %q: %q", instructionsStart+host, instructions)
			}
			compareRecord(t, path, []byte(instructionsStart+instructionsHost+rest))
			continue
		}
		recorded, err := os.ReadFile(filepath.Join(recordDir, path))
		if err != nil {
			t.Fatal(err)
		}
		rest, found := strings.CutPrefix(string(recorded), instructionsStart+instructionsHost)
		if !found {
			t.Fatalf("%s: expected the record to start with %q", path, instructionsStart+instructionsHost)
		}
		if expected := instructionsStart + host + rest; instructions != expected {
			t.Errorf("%s: not the instructions of the record\ngot:      %s\nexpected: %s", path, instructions, expected)
		}
	}
}

// TestDefinitionsServed guards that the definitions of package tools are all a server needs to
// list the tools of ratd: an MCP server of the library given them, and nothing else, has for each
// value of the check of the terminals and for two read budgets the tool list of the record, byte
// for byte. A rat listing the tools of ratd from its own code then lists what ratd serves.
func TestDefinitionsServed(t *testing.T) {
	requireNoMCPGODEBUG(t)
	for name, check := range checkResults() {
		for _, budget := range recordedBudgets {
			definitions, err := tools.Definitions(tools.Facts{BracketedPaste: check.BracketedPaste, Prompts: check.Prompts,
				Statuses: check.Statuses, Pipelines: check.Pipelines, ReadBudget: sizeText(budget.bytes),
				ScreenColumns: tmux.ScreenColumns, ScreenRows: tmux.ScreenRows})
			if err != nil {
				t.Fatal(err)
			}
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			for _, definition := range definitions {
				server.AddTool(definition, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return nil, nil
				})
			}
			list, _ := served(t, server)
			expectRecord(t, filepath.Join(recordDir, "tools", name+"."+budget.name+".json"), list)
		}
	}
}
