//go:build unix

package main

import (
	"path/filepath"
	"testing"
	"time"
)

// The portals of the bridge: the pipe of a portal is made at the transfers directory plus the
// local path the agent gave, one directory for every server, so two portals can not share one
// local path. What a portal does once open is tested in the files of the single mode, one mode or
// the other making no difference to it.

// TestBridgePortalHoldsOneLocalPath guards that a portal whose local path the portal of another
// server already holds is refused (G6), with a sentence naming that server and the paths of its
// portal, so that the agent knows which call to cancel: nothing is made at that path, and the
// other server is never asked. The two calls are two jobs, their remote paths being on two
// machines: the key of neither tells rat they meet, the pipe does.
func TestBridgePortalHoldsOneLocalPath(t *testing.T) {
	shortWait(t, time.Second)
	bt := startBridgeTransfersTest(t, "one", "two")
	held := filepath.Join(bt.servers["one"].remote, "dst.bin")
	bt.expect(t, uploadTool, transferArgs("one", "in.pipe", held, map[string]any{"local_pipe": true}), false,
		"The portal is open: ")
	expectFIFO(t, filepath.Join(bt.local, "in.pipe"))
	other := filepath.Join(bt.servers["two"].remote, "dst.bin")
	bt.expect(t, uploadTool, transferArgs("two", "in.pipe", other, map[string]any{"local_pipe": true}), true,
		"in.pipe is already the pipe of the portal from in.pipe to "+held+" on one: close that portal with cancel, "+
			"or give another local_path.")
	// the pipe of the first portal, untouched, and nothing asked of the second server
	expectFIFO(t, filepath.Join(bt.local, "in.pipe"))
	if got := bt.servers["two"].fake.count(); got != 0 {
		t.Errorf("expected the refused portal to ask nothing of two, got %d requests", got)
	}
}
