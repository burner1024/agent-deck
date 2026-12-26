package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/send"
	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// permissionDialogFixture is a live Claude pane with a Bash permission prompt
// open (captured from Claude Code).
func permissionDialogFixture(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "internal", "tmux", "testdata", "background_work", "workflow-permission-menu.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// A send that skips the readiness wait (--no-wait, the queue worker) to a
// Claude pane with a permission prompt open types nothing while the prompt is
// up: keys typed there answer it, and the session records "User rejected tool
// use" as the operator's refusal. At the hold's end it refuses as menu_open
// with no keys typed, which the send queue retries.
func TestExecuteSendHoldsAtClaudePermissionDialog(t *testing.T) {
	raw, err := os.ReadFile(permissionDialogFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	target := &mockSendRetryTarget{panes: []string{string(raw)}, statuses: []string{"waiting"}}
	tun := noWaitSendTuning()
	tun.preflightWait, tun.settleDelay = 0, 0
	tun.guardHold, tun.guardPoll = 300*time.Millisecond, 50*time.Millisecond

	res, err := executeSend(target, "claude", "idle ping", true, tun)

	if res.delivery != deliveryMenuOpen || !res.untyped {
		t.Fatalf("delivery=%q untyped=%v, want menu_open untyped (err %v)", res.delivery, res.untyped, err)
	}
	if !errors.Is(err, send.ErrMenuOpen) || !strings.Contains(err.Error(), "no keys typed") {
		t.Fatalf("err = %v, want send.ErrMenuOpen saying no keys typed", err)
	}
	if n := atomic.LoadInt32(&target.sendKeysCalls) + atomic.LoadInt32(&target.sendEnterCalls) +
		atomic.LoadInt32(&target.sendCtrlCCalls) + atomic.LoadInt32(&target.sendChunkedCalls); n != 0 {
		t.Fatalf("%d key batches reached a pane with an open permission prompt, want 0", n)
	}
	outcome, _ := classifyChild(map[string]interface{}{"delivery": res.delivery, "error": err.Error()}, 1)
	if outcome != childNotSent {
		t.Fatalf("queue reads the refusal as %v, want childNotSent (retried)", outcome)
	}
}

// End to end on a real tmux pane: the pane shows the captured permission
// prompt, then the operator answers it and the composer returns. Every byte
// that reaches the pane's terminal is recorded, including any typed while the
// prompt was up.
func TestExecuteSendClaudeDialogEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not available")
	}
	rule := strings.Repeat("─", 80)
	for _, tc := range []struct {
		name     string
		closesIn string // shell sleep before the prompt closes; "" keeps it open
		wantKeys string
		wantMenu bool
	}{
		{name: "prompt closes", closesIn: "1", wantKeys: "idle ping\r"},
		{name: "prompt stays open", wantMenu: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			keys := filepath.Join(dir, "keys")
			script := "cat '" + permissionDialogFixture(t) + "'; "
			if tc.closesIn != "" {
				script += "sleep " + tc.closesIn + "; clear; printf '%s\\n❯ \\n%s\\n' " + rule + " " + rule + "; "
			}
			// Raw mode keeps any byte typed during the prompt queued for cat.
			script += "stty raw -echo; exec cat > '" + keys + "'"
			sess := tmux.NewSession("dialog-e2e-"+strings.ReplaceAll(tc.name, " ", "-"), dir)
			if err := sess.Start("bash -c \"" + script + "\""); err != nil {
				t.Fatalf("start pane: %v", err)
			}
			t.Cleanup(func() { _ = sess.Kill() })
			deadline := time.Now().Add(10 * time.Second)
			for {
				if content, err := sess.CapturePaneFresh(); err == nil && strings.Contains(content, "Do you want to proceed?") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the permission prompt never appeared")
				}
				time.Sleep(50 * time.Millisecond)
			}

			tun := noWaitSendTuning()
			tun.preflightWait, tun.settleDelay = 0, 0
			tun.guardHold, tun.guardPoll = 3*time.Second, 100*time.Millisecond
			tun.retry.maxRetries, tun.retry.checkDelay = 2, 50*time.Millisecond
			res, err := executeSend(sess, "claude", "idle ping", true, tun)

			if got := res.delivery == deliveryMenuOpen; got != tc.wantMenu {
				t.Fatalf("delivery=%q err=%v, want menu_open=%v", res.delivery, err, tc.wantMenu)
			}
			var got []byte
			for range 20 { // cat writes what it reads; give the pty a moment
				got, _ = os.ReadFile(keys)
				if len(got) >= len(tc.wantKeys) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !strings.HasPrefix(string(got), tc.wantKeys) || strings.Count(string(got), "idle ping") != strings.Count(tc.wantKeys, "idle ping") {
				t.Fatalf("pane received %q, want %q first and the message once at most", got, tc.wantKeys)
			}
		})
	}
}
