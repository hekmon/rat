package tools

import (
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Facts are the facts of a machine the descriptions of the tools depend on, as plain values: what
// holds in its terminals, as ratd checks it at startup (see tmux.TerminalsCheck, whose fields
// these mirror), its read budget, and the size of a screen. Plain values rather than the types of
// ratd: this package does not import the controller of tmux, which rat has no use for.
type Facts struct {
	// BracketedPaste: pasted text waits for Enter at a bash prompt.
	BracketedPaste bool
	// Prompts: the terminals record when bash shows its prompt, which wait_window waits for.
	Prompts bool
	// Statuses: the terminals record how the last command exited.
	Statuses bool
	// Pipelines: the terminals record how each command of a pipeline exited.
	Pipelines bool
	// ReadBudget is the read budget as ratd writes it for agents (64 KiB): handed as a text, so
	// that a size is written by one code only, which a second one would one day round differently.
	ReadBudget string
	// ScreenColumns and ScreenRows are the size of a screen.
	ScreenColumns, ScreenRows int
}

// PasteWarning ends the instructions of ratd, and replaces what the description of send_text tells
// of pasted text, when bash startup files defeat bracketed paste, or when that could not be
// checked (see checkTerminals in ratd). One text for both.
const PasteWarning = `Multi-line text may run line by line even at a prompt: send one line at a time.`

// KeyNames lists the key names the controller accepts (tmux.CheckKey), one per key, for agents:
// aliases are accepted, not shown. The description of send_keys tells it, and ratd's answer to an
// unknown key.
const KeyNames = "a printable character, Space, Enter, Tab, BTab, BSpace, Escape, Up, Down, Left, Right, Home, " +
	"End, PageUp, PageDown, Insert, Delete, F1 to F12, with modifiers C- (control), M- (alt), S- (shift), " +
	"combinable (C-c, M-x, C-S-Left)"

// NoPromptsText tells why wait_window can not wait, where the terminals record no prompt (see
// checkTerminals in ratd), and what to use instead: in its description, and in its answer.
const NoPromptsText = "rat can not tell when a command finishes on this machine: bash startup files replace " +
	"the PROMPT_COMMAND it relies on. Check windows with list_windows and read_window instead."

// PipelineSentence tells, in the descriptions of the tools telling how commands exited, what they
// tell of a pipeline: ratd itself recommends command 2>&1 | tee log, whose status is tee's. Told
// before the agent meets it, as two statuses for one command can be misread.
const PipelineSentence = "A pipeline (command | tee log) exits with the status of its last command, as in bash: " +
	"when a command before it failed, the status of each is told."

// PromptTool names the tool an agent waits for the prompt of a window with: wait_window where the
// terminals record prompts (it is offered), read_window otherwise. The descriptions name it, and
// ratd's answers.
func PromptTool(prompts bool) string {
	if prompts {
		return WaitWindow
	}
	return ReadWindow
}

// Definitions returns the definitions of the nine tools of ratd for the facts of a machine, sorted
// by name: name, description, annotations and input schema, as ratd serves them. ratd registers
// its tools from them, and rat may list them without asking ratd. The schemas are new at each call
// (see Schemas): a caller serving them many times takes them once, as the schema cache of the SDK
// keys them by pointer. It fails only if a schema can not be inferred.
//
// The annotations are set explicitly: the specification reads a missing destructive or open world
// hint as true. Only the tools sending input reach an open world: what runs in a terminal can
// reach anything, where the other tools act on rat's terminals and on files of its machine.
func Definitions(facts Facts) ([]*mcp.Tool, error) {
	schemas, err := Schemas()
	if err != nil {
		return nil, err
	}
	definitions := []*mcp.Tool{{
		Name:        ListWindows,
		Description: facts.listWindowsDescription(),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, {
		Name:        CreateWindow,
		Description: facts.createWindowDescription(),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true, OpenWorldHint: new(false)},
	}, {
		Name: CloseWindow,
		Description: "Close a window, terminating what runs in it. Keeps running until you kill it: a command " +
			"detached from the window (nohup, setsid, disown), or left in the background by a script.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true, OpenWorldHint: new(false)},
	}, {
		Name:        SendText,
		Description: facts.sendTextDescription(),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, {
		Name: SendKeys,
		Description: "Press keys in a window, in order: to interrupt (C-c), drive a full-screen program (q, Escape, " +
			"arrows), complete (Tab). Key names: " + KeyNames + ". To type text, use send_text.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, {
		Name: ReadWindow,
		Description: fmt.Sprintf("Read what a window displays now: its screen (%d columns, %d rows), preceded by up to "+
			"scrollback_rows rows of history (0 by default). The result holds at most %s: for a long output, run the "+
			"command with | tee /tmp/name.log and use read_file.", facts.ScreenColumns, facts.ScreenRows,
			facts.ReadBudget),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, {
		Name:        WaitWindow,
		Description: facts.waitWindowDescription(),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, {
		Name: WriteFile,
		Description: "Write a whole text file on the machine of the terminals from your context, creating or replacing " +
			"it, with exactly the content given: nothing is added, end it with a new line if the file needs one. The " +
			"path is absolute or starts with ~/. Missing directories are created. " + WriteFileCopyHint,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true, OpenWorldHint: new(false)},
	}, {
		Name: ReadFile,
		Description: fmt.Sprintf("Read a text file on the machine of the terminals into your context: whole lines, from "+
			"start_line (1 by default, negative counts from the end: -100 for the last 100 lines), at most max_lines (all "+
			"by default). The result holds at most %s: a larger file read without a range tells its size and line count, "+
			"for you to pick a range. The path is absolute or starts with ~/. %s", facts.ReadBudget,
			ReadFileCopyHint),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}}
	for _, definition := range definitions {
		definition.InputSchema = schemas[definition.Name]
	}
	slices.SortFunc(definitions, func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	return definitions, nil
}

// createWindowDescription returns the description of create_window: a new window is ready for input
// where the terminals record prompts (see createWindow in ratd), and is to be waited for where they
// do not.
func (f Facts) createWindowDescription() string {
	description := "Create a terminal: a window running bash, in your home directory, one per long running " +
		"command. Windows persist across your restarts: call list_windows first, a window named main already " +
		"exists, and close the windows you are done with (close_window)."
	if f.Prompts {
		return description + " Returns once bash shows its prompt, ready for input."
	}
	return description + " Wait for the prompt of a new window (" + PromptTool(f.Prompts) + ") before sending text to it."
}

// pipelineHint returns what the descriptions of the tools telling how commands exited add for
// pipelines, where the terminals record their statuses (see PipelineSentence).
func (f Facts) pipelineHint() string {
	if !f.Pipelines {
		return ""
	}
	return " " + PipelineSentence
}

// listWindowsDescription returns the description of list_windows, telling the exit status of commands
// only where the terminals record it, and of the commands of a pipeline where they record those.
func (f Facts) listWindowsDescription() string {
	if f.Statuses {
		return "List your terminals: each window with its foreground command, working directory, last activity, " +
			"and how its last command exited once bash is back at its prompt. The cheap way to check whether a " +
			"command finished: an exit status shows it did (ssh shows as ssh even when idle, and what runs within " +
			"it shows no exit status)." + f.pipelineHint()
	}
	return "List your terminals: each window with its foreground command, working directory and last " +
		"activity. The cheap way to check whether a command finished: bash in the foreground means the " +
		"terminal waits for input (bash scripts, builtins and loops show as bash too, and ssh shows as ssh even " +
		"when idle)."
}

// sendTextDescription returns the description of send_text, telling that pasted text waits for
// Enter at a bash prompt only where the terminals keep bracketed paste. Elsewhere, it warns as the
// instructions do (PasteWarning): clients may not pass the instructions on, and a tool always comes
// with its description.
func (f Facts) sendTextDescription() string {
	// what the text meets, and the rule it calls for
	pasting := PasteWarning
	if f.BracketedPaste {
		pasting = "At a bash prompt, the text waits on the command line, new lines included: nothing runs until " +
			"Enter. Otherwise (while a command runs, or before a new window shows its prompt), the text is read as " +
			"typed, a new line as Enter: the running program gets it first, then bash runs the rest line by line once " +
			"back at its prompt. So before pasting several lines, wait for the prompt (" + PromptTool(f.Prompts) + ")."
	}
	// how a command in the foreground of its window is followed: wait_window only where it can wait
	// (see waitWindowDescription)
	following := "list_windows tells whether it still runs, read_window shows its progress"
	if f.Prompts {
		following = "wait_window waits for it, " + following
	}
	return "Paste text in a window, then press Enter if enter is true. Returns at once, without waiting for the " +
		"command. " + pasting + " Run each long running command in the foreground of a window of its own " +
		"(create_window), rather than in the background (&, nohup): " + following + ", with no need for a script " +
		"to check jobs or their logs."
}

// waitWindowDescription returns the description of wait_window. Where the terminals record no
// prompt, the tool is offered all the same, telling why it can not wait: an agent is better told
// than left wondering where a tool went.
func (f Facts) waitWindowDescription() string {
	description := fmt.Sprintf("Wait until the command sent last to a window finished: bash is back at its "+
		"prompt. Returns as soon as it is, or after max_seconds (%d by default, %d at most), in one line: how the "+
		"command exited, or what still runs and since when. To wait longer, call it again once it returns: several "+
		"calls at once on a window wait together, no longer than one. read_window shows the screen. Not seen as "+
		"finished: a program waiting for input (y/n, a password), and what runs within ssh or an interpreter. Seen "+
		"as finished at once: a command run in the background (&, nohup).",
		DefaultWaitSeconds, MaxWaitSeconds)
	description += f.pipelineHint()
	if !f.Prompts {
		description = "Wait until the command sent last to a window finished. Unavailable: " + NoPromptsText
	}
	return description
}
