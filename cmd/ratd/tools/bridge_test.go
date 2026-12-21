package tools

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// bridgeTexts are the descriptions of the tools of the bridge, and of the argument naming the
// server, word for word as they must read. A description built from the sentences of ratd that no
// longer reads as it should fails here.
var bridgeTexts = map[string]string{
	CloseWindow:    `Close a window, terminating what runs in it. Keeps running until you kill it: a command detached from the window (nohup, setsid, disown), or left in the background by a script.`,
	CreateWindow:   `Create a terminal on a server: a window running bash, in your home directory, one per long running command. Windows persist across your restarts: call list_windows first, a window named main already exists, and close the windows you are done with (close_window). Returns once bash shows its prompt, ready for input. On a server whose terminals show no prompt, it returns at once and read_window shows when the window is ready: list_servers names those.`,
	ListServers:    `List the servers this bridge reaches: their names, whether each answers now, and what the ratd of each machine says of it (where commands run, how to tell whether a command finished, and what its terminals do with pasted text). Call it before the other tools: their server argument takes one of these names.`,
	ListWindows:    `List your terminals on a server: each window with its foreground command, working directory, last activity, and how its last command exited once bash is back at its prompt. The cheap way to check whether a command finished: an exit status shows it did, and bash in the foreground means the terminal waits for input (bash scripts, builtins and loops show as bash too, and ssh shows as ssh even when idle, and what runs within it shows no exit status). A pipeline (command | tee log) exits with the status of its last command, as in bash; when a command before it failed, the status of each is told where the terminals of that server record them. A server whose terminals record no exit status is named by list_servers.`,
	ReadFile:       `Read a text file on the machine of the terminals into your context: whole lines, from start_line (1 by default, negative counts from the end: -100 for the last 100 lines), at most max_lines (all by default). The result holds at most the read budget of that server, which its admin sets: a larger file read without a range tells its size and line count, for you to pick a range. The path is absolute or starts with ~/. To copy a file to your filesystem without reading it, use a tool copying files by path if you have one.`,
	ReadWindow:     `Read what a window displays now: its screen, preceded by up to scrollback_rows rows of history (0 by default). The result holds at most the read budget of that server, which its admin sets: for a long output, run the command with | tee /tmp/name.log and use read_file.`,
	SendKeys:       `Press keys in a window, in order: to interrupt (C-c), drive a full-screen program (q, Escape, arrows), complete (Tab). Key names: a printable character, Space, Enter, Tab, BTab, BSpace, Escape, Up, Down, Left, Right, Home, End, PageUp, PageDown, Insert, Delete, F1 to F12, with modifiers C- (control), M- (alt), S- (shift), combinable (C-c, M-x, C-S-Left). To type text, use send_text.`,
	SendText:       `Paste text in a window, then press Enter if enter is true. Returns at once, without waiting for the command. At a bash prompt, the text waits on the command line, new lines included: nothing runs until Enter. Otherwise (while a command runs, or before a new window shows its prompt), the text is read as typed, a new line as Enter: the running program gets it first, then bash runs the rest line by line once back at its prompt. So before pasting several lines, wait for the prompt (wait_window, or read_window on a server that shows none). On a server whose bash startup files defeat bracketed paste, multi-line text may run line by line even at a prompt: list_servers names those, and there send one line at a time. Run each long running command in the foreground of a window of its own (create_window), rather than in the background (&, nohup): wait_window waits for it, list_windows tells whether it still runs, read_window shows its progress, with no need for a script to check jobs or their logs.`,
	WaitWindow:     `Wait until the command sent last to a window finished: bash is back at its prompt. Returns as soon as it is, or after max_seconds (20 by default, 50 at most), in one line: how the command exited, or what still runs and since when. To wait longer, call it again once it returns: several calls at once on a window wait together, no longer than one. read_window shows the screen. Not seen as finished: a program waiting for input (y/n, a password), and what runs within ssh or an interpreter. Seen as finished at once: a command run in the background (&, nohup). A pipeline (command | tee log) exits with the status of its last command, as in bash; when a command before it failed, the status of each is told where the terminals of that server record them. On a server whose bash startup files replace the PROMPT_COMMAND this relies on, it is unavailable and says so when called: list_servers names those, where list_windows and read_window are the way.`,
	ServerArgument: `The server to act on: one of the names of this bridge's configuration. list_servers names them and tells what each machine records.`,
	WriteFile:      `Write a whole text file on the machine of the terminals from your context, creating or replacing it, with exactly the content given: nothing is added, end it with a new line if the file needs one. The path is absolute or starts with ~/. Missing directories are created. To copy a file from your filesystem without it entering your context, use a tool copying files by path if you have one, otherwise have a subagent read it and write it, if you can start one.`,
}

// TestBridgeDescriptions guards the description of each tool the bridge serves, word for word, and
// that the three naming no fact of a machine are ratd's own, whatever the machine of a ratd.
func TestBridgeDescriptions(t *testing.T) {
	definitions, err := BridgeDefinitions([]string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range definitions {
		if expected := bridgeTexts[definition.Name]; definition.Description != expected {
			t.Errorf("%s:\nexpected %q\n     got %q", definition.Name, expected, definition.Description)
		}
	}
	// the three with no variant of ratd's own: one description, served by both
	for bits := range 16 {
		facts := Facts{BracketedPaste: bits&1 != 0, Prompts: bits&2 != 0, Statuses: bits&4 != 0,
			Pipelines: bits&8 != 0, ReadBudget: "64 KiB", ScreenColumns: 200, ScreenRows: 24}
		ratd, err := Definitions(facts)
		if err != nil {
			t.Fatal(err)
		}
		for _, definition := range ratd {
			if !slices.Contains([]string{CloseWindow, SendKeys, WriteFile}, definition.Name) {
				continue
			}
			if definition.Description != bridgeTexts[definition.Name] {
				t.Errorf("%+v: %s: the bridge and ratd do not serve the same description", facts, definition.Name)
			}
		}
	}
}

// TestBridgeDefinitions guards the tools defined here: the nine of ratd and list_servers, ten,
// sorted by name, each with the annotations of ratd for the nine, and for list_servers a schema
// taking no argument and the annotations of a tool that reads every server. The two file transfers
// rat serves with a transfers directory are not among them: it builds them itself, and joins them
// to this list where it serves them (see cmd/rat).
func TestBridgeDefinitions(t *testing.T) {
	definitions, err := BridgeDefinitions([]string{"one"})
	if err != nil {
		t.Fatal(err)
	}
	expected := slices.Sorted(slices.Values([]string{ListWindows, CreateWindow, CloseWindow, SendText, SendKeys,
		ReadWindow, WaitWindow, WriteFile, ReadFile, ListServers}))
	names := make([]string, len(definitions))
	annotations := Annotations()
	for i, definition := range definitions {
		names[i] = definition.Name
		if definition.Name == ListServers {
			if a := definition.Annotations; a == nil || !a.ReadOnlyHint || !a.IdempotentHint ||
				a.DestructiveHint != nil || a.OpenWorldHint == nil || !*a.OpenWorldHint {
				t.Errorf("%s: unexpected annotations %+v", definition.Name, definition.Annotations)
			}
			if schema := marshalSchema(t, definition.InputSchema); schema != `{"type":"object","additionalProperties":false}` {
				t.Errorf("%s: expected an object with no property, got %s", definition.Name, schema)
			}
			continue
		}
		// as served: the hints are pointers, which compare as pointers
		if got, expected := mustMarshal(t, definition.Annotations),
			mustMarshal(t, annotations[definition.Name]); !bytes.Equal(got, expected) {
			t.Errorf("%s: expected the annotations of ratd %s, got %s", definition.Name, expected, got)
		}
	}
	if !slices.Equal(names, expected) {
		t.Errorf("expected the tools %v, got %v", expected, names)
	}
}

// TestBridgeServerArgument guards the argument the bridge adds to each tool of ratd: the properties
// of ratd as they are and in their order, then server, last in required too, a string whose enum
// holds the names of the servers in their order, with its description word for word.
func TestBridgeServerArgument(t *testing.T) {
	names := []string{"two", "one", "three"}
	definitions, err := BridgeDefinitions(names)
	if err != nil {
		t.Fatal(err)
	}
	ratd, err := Schemas()
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range definitions {
		if definition.Name == ListServers {
			continue
		}
		data := []byte(marshalSchema(t, definition.InputSchema))
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatal(err)
		}
		// the properties of ratd, as they are, then server
		before := ratd[definition.Name]
		expectedOrder := append(slices.Clone(before.PropertyOrder), ServerArgument)
		properties, _, _ := bytes.Cut(bytes.TrimPrefix(data, []byte(`{"type":"object","properties":`)), []byte(`,"required":`))
		if order := orderedKeys(t, properties); !slices.Equal(order, expectedOrder) {
			t.Errorf("%s: expected the properties %v, got %v", definition.Name, expectedOrder, order)
		}
		for name, property := range before.Properties {
			if got := schema.Properties[name]; string(got) != marshalSchema(t, property) {
				t.Errorf("%s: property %s: expected %s, got %s", definition.Name, name,
					marshalSchema(t, property), got)
			}
		}
		if expectedRequired := append(slices.Clone(before.Required), ServerArgument); !slices.Equal(schema.Required,
			expectedRequired) {
			t.Errorf("%s: expected required %v, got %v", definition.Name, expectedRequired, schema.Required)
		}
		expectedArgument := `{"type":"string","description":` + string(mustMarshal(t, bridgeTexts[ServerArgument])) +
			`,"enum":["two","one","three"]}`
		if got := string(schema.Properties[ServerArgument]); got != expectedArgument {
			t.Errorf("%s: expected the server argument %s, got %s", definition.Name, expectedArgument, got)
		}
	}
}

// marshalSchema returns the JSON of a schema as the MCP library serves it.
func marshalSchema(t *testing.T, schema any) string {
	t.Helper()
	if _, ok := schema.(*jsonschema.Schema); !ok {
		t.Fatalf("expected a schema, got %T", schema)
	}
	return string(mustMarshal(t, schema))
}

// mustMarshal returns the JSON of value.
func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// orderedKeys returns the keys of the JSON object data, in the order they are written.
func orderedKeys(t *testing.T, data []byte) []string {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	if _, err := decoder.Token(); err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	var keys []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatalf("%s: %v", data, err)
		}
		name, ok := key.(string)
		if !ok {
			t.Fatalf("%s: expected a key, got %v", data, key)
		}
		keys = append(keys, name)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
	}
	return keys
}
