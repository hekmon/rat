package tools

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The bridge is rat started with a file naming several servers: it answers the handshake and the
// tool list itself, from its own release, and sends each tool call to the server the call names
// (see cmd/rat). The ten tools it serves whatever else it was started with are defined here, next
// to those of ratd: the nine of ratd, each with one argument more naming the server to act on, and
// list_servers, which rat answers itself. With a transfers directory it serves two more, its own
// file transfers, which it builds itself: only the texts of their copy hints are here (see
// CopyHints), their definitions living where rat runs them, and the argument naming the server is
// added to their schemas as it is added here (see AddServerArgument).
//
// The descriptions reword ratd's for a machine the bridge does not know: it serves one tool list
// for every server, so no number of a machine (a read budget, the size of a screen) and no result
// of the checks ratd makes of its terminals can be in them. A sentence written in the same words
// on both sides is one string, in definitions.go, reached from here; what the bridge says in other
// words is its own string here, free to drift. The annotations and the input schemas are ratd's
// own (Annotations, Schemas), written once.

// ListServers is the name of the tool of the bridge naming the servers it reaches. The nine tools
// it serves beside it are ratd's; the two it serves with a transfers directory are rat's own
// ([UploadFile], [DownloadFile]).
const ListServers = "list_servers"

// ServerArgument is the argument every tool of ratd takes in the bridge, naming the server the
// call acts on, as do the two file transfers of rat there.
const ServerArgument = "server"

// The texts of the bridge: what it says in other words than ratd, a machine of its own being
// unknown to it.
const (
	// bridgeBudget replaces the read budget ratd names in read_window and read_file (64 KiB): the
	// budget is each server's, and its value lives on that server.
	bridgeBudget = "the read budget of that server, which its admin sets"

	// bridgeCheapWay is the second sentence of list_windows: it tells both ways of seeing that a
	// command finished, where ratd tells the one its terminals allow.
	bridgeCheapWay = "The cheap way to check whether a command finished: an exit status shows it did, and bash " +
		"in the foreground means the terminal waits for input (bash scripts, builtins and loops show as bash " +
		"too, and ssh shows as ssh even when idle, and what runs within it shows no exit status)."
	// bridgePipelineSentence is PipelineSentence where the terminals of a server may record the status
	// of each command of a pipeline, or may not.
	bridgePipelineSentence = "A pipeline (command | tee log) exits with the status of its last command, as in " +
		"bash; when a command before it failed, the status of each is told where the terminals of that server " +
		"record them."
	// bridgeNoStatuses ends list_windows: list_servers tells the servers whose terminals record no
	// exit status, which ratd tells by leaving it out of its own description.
	bridgeNoStatuses = "A server whose terminals record no exit status is named by list_servers."

	// bridgeNoPromptOnCreate ends create_window where ratd either returns at the prompt or tells to
	// wait for it: both answers are possible, one per server.
	bridgeNoPromptOnCreate = "On a server whose terminals show no prompt, it returns at once and read_window " +
		"shows when the window is ready: list_servers names those."

	// bridgePromptTools fills the %s of pastingAtPrompt, where ratd names the one tool its terminals
	// allow (PromptTool).
	bridgePromptTools = WaitWindow + ", or " + ReadWindow + " on a server that shows none"
	// bridgeNoBracketedPaste is PasteWarning as a server among several: ratd replaces what it tells of
	// pasted text with that warning, where the bridge adds it.
	bridgeNoBracketedPaste = "On a server whose bash startup files defeat bracketed paste, multi-line text may " +
		"run line by line even at a prompt: list_servers names those, and there send one line at a time."

	// bridgeNoPromptsOnWait ends wait_window: where ratd replaces its description with NoPromptsText,
	// the bridge tells that the tool is unavailable on such a server and says so when called.
	bridgeNoPromptsOnWait = "On a server whose bash startup files replace the PROMPT_COMMAND this relies on, it " +
		"is unavailable and says so when called: list_servers names those, where list_windows and read_window " +
		"are the way."

	// listServersDescription is the description of list_servers, the tool an agent reads the facts of
	// each machine from: no description of the nine can name them, being served for every server.
	listServersDescription = "List the servers this bridge reaches: their names, whether each answers now, and " +
		"what the ratd of each machine says of it (where commands run, how to tell whether a command finished, " +
		"and what its terminals do with pasted text). Call it before the other tools: their " + ServerArgument +
		" argument takes one of these names."
	// serverArgumentDescription is the description of the server argument of each tool of ratd.
	serverArgumentDescription = "The server to act on: one of the names of this bridge's configuration. " +
		ListServers + " names them and tells what each machine records."
)

// bridgeDescriptions returns the description of each tool of ratd as the bridge serves it, by
// name. Three of them are ratd's own, word for word: they name no fact of a machine.
func bridgeDescriptions() map[string]string {
	return map[string]string{
		ListWindows: fmt.Sprintf(listWindowsStatusesFirst, onServer) + " " + bridgeCheapWay + " " +
			bridgePipelineSentence + " " + bridgeNoStatuses,
		CreateWindow: fmt.Sprintf(createWindowFirst, onServer) + " " + promptReadySentence + " " +
			bridgeNoPromptOnCreate,
		CloseWindow: closeWindowDescription,
		SendText: fmt.Sprintf(sendTextFrame, fmt.Sprintf(pastingAtPrompt, bridgePromptTools)+" "+
			bridgeNoBracketedPaste, followingWithWait),
		SendKeys:   sendKeysDescription,
		ReadWindow: fmt.Sprintf(readWindowFormat, "", bridgeBudget),
		WaitWindow: fmt.Sprintf(waitWindowFirst, DefaultWaitSeconds, MaxWaitSeconds) + " " +
			bridgePipelineSentence + " " + bridgeNoPromptsOnWait,
		WriteFile: writeFileDescription,
		ReadFile:  fmt.Sprintf(readFileFormat, bridgeBudget),
	}
}

// BridgeDefinitions returns the definitions of the ten tools the bridge serves whatever else it
// was started with, for the servers named, sorted by name: the nine of ratd, each with the
// annotations and the input schema of ratd plus the argument naming the server to act on, and
// list_servers, which takes no argument. The names are the names of the servers of the file, in
// their order: they are the enum of that argument. The two file transfers rat serves with a
// transfers directory are not here: rat builds them where it runs them, and adds the same argument
// to their schemas (see AddServerArgument).
//
// The definitions do not depend on which server answers, nor on what any of them tells: with
// several servers one is always down or of another version, and a tool list that changed with them
// would make an agent's tools come and go. A tool a newer server has is therefore not offered, and
// a description may not match a server of another version, which list_servers tells.
//
// The schemas are new at each call (see Schemas): a caller serving them many times takes them
// once, as the schema cache of the SDK keys them by pointer. It fails if a schema can not be
// inferred, or if a tool of ratd has no description or no annotations here: a tool added to ratd
// is to be given both, rather than silently served with ratd's own text about a machine.
func BridgeDefinitions(names []string) ([]*mcp.Tool, error) {
	schemas, err := bridgeSchemas(names)
	if err != nil {
		return nil, err
	}
	descriptions, annotations := bridgeDescriptions(), Annotations()
	definitions := make([]*mcp.Tool, 0, len(schemas)+1)
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		description, annotation := descriptions[name], annotations[name]
		if description == "" || annotation == nil {
			return nil, fmt.Errorf("tool %s: no description or no annotations for the bridge", name)
		}
		definitions = append(definitions, &mcp.Tool{Name: name, Description: description,
			Annotations: annotation, InputSchema: schemas[name]})
	}
	// an object with no property: the tool takes no argument, not even a server, naming them all
	schema, err := jsonschema.ForType(reflect.TypeFor[NoInput](), &jsonschema.ForOptions{})
	if err != nil {
		return nil, fmt.Errorf("input schema of %s: %w", ListServers, err)
	}
	definitions = append(definitions, &mcp.Tool{
		Name:        ListServers,
		Description: listServersDescription,
		// it reaches every server, where the tools of ratd act on rat's own terminals and files
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: new(true)},
		InputSchema: schema,
	})
	slices.SortFunc(definitions, func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	return definitions, nil
}

// bridgeSchemas returns the input schema of each tool of ratd as the bridge serves it, by name:
// the schema of ratd (Schemas) with one property more, server, naming the server to act on (see
// AddServerArgument).
//
// The enum of that argument is what an agent reads, not a gate: the bridge checks the name itself,
// the MCP library never being asked to validate a call (it would answer a text of its own, where
// the bridge tells which servers it reaches and that list_servers names them).
func bridgeSchemas(names []string) (map[string]*jsonschema.Schema, error) {
	schemas, err := Schemas()
	if err != nil {
		return nil, err
	}
	for _, schema := range schemas {
		AddServerArgument(schema, names)
	}
	return schemas, nil
}

// AddServerArgument adds to schema, the input schema of a tool rat serves with a file naming
// several servers, the argument naming the server to act on: a string whose enum holds the names
// given, in their order, last among the properties and last in required. The nine tools of ratd
// take it here (see bridgeSchemas), the two file transfers of rat where rat builds them (see
// cmd/rat): one argument, one description, added the same way to both, so that an agent reads the
// same thing of every tool of the bridge.
//
// The enum is what an agent reads, not a gate: rat checks the name itself (see bridgeSchemas).
func AddServerArgument(schema *jsonschema.Schema, names []string) {
	enum := make([]any, len(names))
	for i, name := range names {
		enum[i] = name
	}
	if schema.Properties == nil {
		// list_windows takes no argument of ratd's: the server is its first
		schema.Properties = map[string]*jsonschema.Schema{}
	}
	schema.Properties[ServerArgument] = &jsonschema.Schema{Type: "string", Enum: enum,
		Description: serverArgumentDescription}
	// last among the properties, and last required: the arguments of the tool first, as ratd
	// orders them, then what the bridge adds
	schema.PropertyOrder = append(schema.PropertyOrder, ServerArgument)
	schema.Required = append(schema.Required, ServerArgument)
}
