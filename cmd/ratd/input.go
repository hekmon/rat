package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/tmux"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addInputTools adds the tools sending input to the windows of session, as their definitions tell
// (see tools.Definitions).
func (d *daemon) addInputTools(server *mcp.Server, session string, logger *slog.Logger) {
	mcp.AddTool(server, d.definitions[tools.SendText], tool(logger, tools.SendText,
		func(in tools.SendTextInput) string { return in.Window },
		func(ctx context.Context, in tools.SendTextInput) result { return d.sendText(ctx, session, in) }))
	mcp.AddTool(server, d.definitions[tools.SendKeys], tool(logger, tools.SendKeys,
		func(in tools.SendKeysInput) string { return in.Window },
		func(ctx context.Context, in tools.SendKeysInput) result { return d.sendKeys(ctx, session, in) }))
}

// sendText pastes the text of in, then presses Enter if asked. A text holding a control character
// is refused, naming it, and nothing is sent (see tmux.CheckText): the tools to use instead depend
// on what the agent meant, keys or content. The log line tells the size of the text, never the text.
func (d *daemon) sendText(ctx context.Context, session string, in tools.SendTextInput) result {
	attrs := []any{"text_bytes", len(in.Text), "enter", in.Enter}
	if in.Text == "" && !in.Enter {
		return result{outcome: message, text: fmt.Sprintf("Nothing sent to %s: the text is empty, and enter false.", in.Window),
			attrs: attrs}
	}
	if err := tmux.CheckText(in.Text); err != nil {
		return result{outcome: failed, err: err, attrs: attrs, text: fmt.Sprintf("Nothing sent to %s: the text holds a "+
			"%s. A text holds no control character but tab and new lines: press keys (Escape, C-c…) with send_keys, "+
			"and write content holding control characters with write_file.", in.Window, err)}
	}
	err := d.controller.SendText(ctx, session, in.Window, in.Text, in.Enter)
	r := d.sent(ctx, session, in.Window, err)
	if r.outcome == done {
		switch {
		case in.Text == "":
			r.text = fmt.Sprintf("Enter pressed in %s.", in.Window)
		case in.Enter:
			r.text = fmt.Sprintf("Pasted in %s, then Enter pressed.", in.Window)
		default:
			r.text = fmt.Sprintf("Pasted in %s, Enter not pressed.", in.Window)
		}
	}
	r.attrs = attrs
	return r
}

// sendKeys presses the keys of in. An unknown key name is refused, naming it, and nothing is sent:
// tmux would type it as text. The log line tells the number of keys, never the keys: they can
// spell a password one key at a time. Nor the key refused, told by its position: an agent mistaking
// send_keys for send_text may give a password, or a whole command, as a key name.
func (d *daemon) sendKeys(ctx context.Context, session string, in tools.SendKeysInput) result {
	attrs := []any{"keys", len(in.Keys)}
	if len(in.Keys) == 0 {
		return result{outcome: failed, text: "No key to press: give at least one key name.", attrs: attrs}
	}
	for i, key := range in.Keys {
		if tmux.CheckKey(key) != nil {
			// not the error of CheckKey, which quotes the key for callers to tell it
			err := fmt.Errorf("%w: key %d of %d", tmux.ErrInvalidKey, i+1, len(in.Keys))
			return result{outcome: failed, err: err, attrs: attrs,
				text: fmt.Sprintf("Unknown key %q: key names are %s. To type text, use send_text.", key, tools.KeyNames)}
		}
	}
	r := d.sent(ctx, session, in.Window, d.controller.SendKeys(ctx, session, in.Window, in.Keys...))
	if r.outcome == done {
		r.text = fmt.Sprintf("Pressed in %s: %s.", in.Window, strings.Join(in.Keys, " "))
	}
	r.attrs = attrs
	return r
}

// sent returns the result of sending input to window of session, which failed with err, if not
// nil. A missing session is created, but nothing is sent: bash is still starting in the new main,
// and a pasted text would run line by line. This is the usual case after a tmux restart, when the
// agent retries its command.
func (d *daemon) sent(ctx context.Context, session, window string, err error) result {
	if err == nil {
		return result{outcome: done}
	}
	if !errors.Is(err, tmux.ErrSessionNotFound) {
		return failure(ctx, err, window)
	}
	if _, err = d.createSession(ctx, session); err != nil {
		return failure(ctx, err, window)
	}
	text := "Nothing was sent: your terminals did not exist, main was just created and bash is starting."
	if window == tmux.FirstWindow {
		text += " Wait for its prompt (" + tools.PromptTool(d.terminals.Prompts) + "), then send again."
	} else {
		text += fmt.Sprintf(" Window %s does not exist: create it with create_window.", window)
	}
	return result{outcome: failed, text: text, err: tmux.ErrSessionNotFound}
}
