package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A child launched with a kickoff (`launch -m`, `-message-file`) settles at its
// prompt before that first turn starts. For Codex the kickoff rides the command
// line and Codex submits it after its composer is drawn; for Claude it is typed
// once the prompt is ready. That edge reached the parent's inbox (urgent for
// Codex, which got no fresh-start token, an info line for Claude) and blocked
// the parent's Stop hook. A start with a kickoff now leaves a token marked
// Kickoff, and its boot writes nothing; the kickoff turn's end is delivered as
// before.

// codexKickoffStart writes the token noteFreshStart leaves for a fresh Codex
// start at at: the hook file's Codex turn identity, and whether it carries a
// kickoff.
func (f *codexTurnFixture) codexKickoffStart(at time.Time, kickoff bool) {
	turn := readFreshStartCodexTurn(f.child.ID)
	writeTokenFile(freshStartDir, f.child.ID, ".json", freshStartToken{At: at, Codex: &turn, Kickoff: kickoff})
}

func (f *codexTurnFixture) pendingRecords(t *testing.T) []string {
	t.Helper()
	events, err := ReadInboxEvents(f.parent.ID)
	if err != nil {
		t.Fatalf("ReadInboxEvents: %v", err)
	}
	var out []string
	for _, r := range events {
		tier := "info"
		if r.IsUrgent() {
			tier = "urgent"
		}
		out = append(out, tier+": "+r.ToStatus)
	}
	return out
}

// installCodexNotify points CODEX_HOME at a config that runs the agent-deck
// notify hook, which a Codex fresh-start token needs (codexTurnsObservable).
func installCodexNotify(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("notify = [\"agent-deck\", \"codex-notify\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", dir)
}

// stubPaneSubstate makes the daemon's pane substate return *sub, both the live
// read and the one the last status pass cached: in production both read the
// same instance substate.
func stubPaneSubstate(t *testing.T, sub *string) {
	t.Helper()
	old, oldCached := restartPaneSubstate, turnCachedSubstate
	restartPaneSubstate = func(*Instance) string { return *sub }
	turnCachedSubstate = func(*Instance) Substate { return Substate(*sub) }
	t.Cleanup(func() { restartPaneSubstate, turnCachedSubstate = old, oldCached })
}

func TestKickoffBoot_Codex(t *testing.T) {
	type step func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string)
	boot := func(to string) step {
		return func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string) {
			f.pass(t, "running", t0) // Codex drawing its composer
			f.pass(t, to, t0.Add(time.Second))
			f.pass(t, to, t0.Add(2*time.Second))
		}
	}
	turn := func(notify bool) step {
		return func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string) {
			f.pass(t, "running", t0.Add(5*time.Second))
			f.pass(t, "running", t0.Add(20*time.Second))
			if notify {
				f.writeHook(t, "turn-kickoff", t0.Add(30*time.Second))
			}
			f.pass(t, "waiting", t0.Add(31*time.Second))
			f.pass(t, "waiting", t0.Add(33*time.Second))
		}
	}
	for _, c := range []struct {
		name    string
		kickoff bool
		steps   []step
		want    []string
		left    bool
	}{
		{"boot at waiting: nothing", true, []step{boot("waiting")}, nil, true},
		{"boot at idle: nothing", true, []step{boot("idle")}, nil, true},
		{"boot, then the kickoff turn ends", true, []step{boot("waiting"), turn(true)}, []string{"urgent: waiting"}, false},
		// The run after the boot is the kickoff leaving its prompt.
		{"boot, then the kickoff turn ends with its notify dropped", true, []step{boot("waiting"), turn(false)}, []string{"urgent: waiting"}, false},
		{"the boot drawn running only: the kickoff turn ends", true, []step{turn(true)}, []string{"urgent: waiting"}, false},
		{"a daemon restart between the boot and the turn", true, []step{boot("waiting"), func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string) {
			f.d.codexTurns = nil
			f.prev = map[string]string{}
		}, turn(false)}, []string{"urgent: waiting"}, false},
		// A menu or an error banner at the prompt is delivered as before.
		{"a menu at the prompt", true, []step{func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string) {
			*sub = string(SubstateInteractiveMenu)
			f.pass(t, "running", t0)
			f.pass(t, "waiting", t0.Add(time.Second))
		}}, []string{"urgent: waiting"}, true},
		{"an error", true, []step{func(t *testing.T, f *codexTurnFixture, t0 time.Time, sub *string) {
			f.pass(t, "running", t0)
			f.pass(t, "error", t0.Add(time.Second))
		}}, []string{"urgent: error"}, false},
		// With no kickoff the boot is the info line #2954 gives a Claude child.
		{"no kickoff: one info line, then the first turn", false, []step{boot("waiting"), turn(true)}, []string{"info: waiting", "urgent: waiting"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCodexTurnFixture(t, "codex")
			sub := string(SubstateNone)
			stubPaneSubstate(t, &sub)
			t0 := time.Now()
			f.codexKickoffStart(t0.Add(-time.Second), c.kickoff)
			for _, s := range c.steps {
				s(t, f, t0, &sub)
			}
			if got := f.pendingRecords(t); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Fatalf("records:\n got %q\nwant %q", got, c.want)
			}
			if c.want == nil && InboxHasUrgentPending(f.parent.ID) {
				t.Fatal("the boot must not block the parent's Stop hook")
			}
			if hasFreshStartToken(f.child.ID) != c.left {
				t.Fatalf("token left = %v, want %v", !c.left, c.left)
			}
		})
	}
}

// A Codex child that sits at its prompt past the boot timeout with the kickoff
// never started is news: the parent is told it is waiting.
func TestKickoffBoot_CodexPastTheBootTimeout(t *testing.T) {
	f := newCodexTurnFixture(t, "codex")
	sub := string(SubstateNone)
	stubPaneSubstate(t, &sub)
	t0 := time.Now()
	f.codexKickoffStart(t0.Add(-3*time.Minute), true)
	f.pass(t, "running", t0)
	f.pass(t, "waiting", t0.Add(time.Second))
	// No hook evidence: the edge is recorded once the pane has settled.
	f.pass(t, "waiting", t0.Add(codexTurnFallbackAfter+2*time.Second))
	if got := f.pendingRecords(t); strings.Join(got, "\n") != "urgent: waiting" {
		t.Fatalf("records %q, want the waiting edge", got)
	}
	if hasFreshStartToken(f.child.ID) {
		t.Fatal("the token is spent past the boot timeout")
	}
}

// A Claude child whose kickoff is typed after its prompt is ready: the boot
// writes nothing, and the kickoff's turn is delivered as before.
func TestKickoffBoot_Claude(t *testing.T) {
	kickoffStart := func(f *turnTestFixture, at time.Time) {
		writeTokenFile(freshStartDir, f.child.ID, ".json", freshStartToken{At: at, SessionID: f.child.ClaudeSessionID, Kickoff: true})
	}
	for _, c := range []struct {
		name string
		run  func(t *testing.T, f *turnTestFixture)
		want []string
		left bool
	}{
		{"boot seen on every path", func(t *testing.T, f *turnTestFixture) {
			f.observeAllPaths(f.idle())
			f.observeAllPaths(f.status("waiting"))
		}, nil, true},
		{"boot, then the kickoff's turn", func(t *testing.T, f *turnTestFixture) {
			f.observeAllPaths(f.idle())
			f.appendTurn(t, fxHuman("u1", "reply pong"), fxAssistantText("a1", "pong"))
			f.bootSeen()
			f.d.emitTurn("default", f.child, f.byID, "running", "waiting", time.Now(), true)
		}, []string{"info: pong"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTurnTestFixture(t)
			st := stubRestartPIDs(t)
			st.substate = string(SubstateIdleAtEmptyPrompt)
			kickoffStart(f, time.Now().Add(-time.Second))
			st.hook = sessionStartNow()
			c.run(t, f)
			if got := f.pending(t); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Fatalf("records:\n got %q\nwant %q", got, c.want)
			}
			if *f.sends != 0 || InboxHasUrgentPending(f.parent.ID) {
				t.Fatalf("nothing may wake the parent or block its Stop, sends=%d", *f.sends)
			}
			if f.freshTokenLeft() != c.left {
				t.Fatalf("token left = %v, want %v", !c.left, c.left)
			}
		})
	}
}

// The start records a Codex token when the child's turn ends reach its hook
// file, with Kickoff when the start carries the first prompt.
func TestKickoffBoot_CodexStartLeavesAToken(t *testing.T) {
	const notify = "notify = [\"agent-deck\", \"codex-notify\"]\n"
	for _, c := range []struct {
		name    string
		config  string
		setup   func(inst *Instance)
		kickoff bool
		token   bool
	}{
		{"bare codex, kickoff", notify, nil, true, true},
		{"bare codex, no kickoff", notify, nil, false, true},
		{"a wrapper that appends switches (launch -cmd 'codex --yolo')", notify, func(inst *Instance) {
			inst.Wrapper = "{command} --dangerously-bypass-approvals-and-sandbox --yolo"
		}, true, true},
		{"notify not installed", "model = \"gpt-5\"\n", nil, true, false},
		{"another notify program", "notify = [\"notify-send\", \"done\"]\n", nil, true, false},
		{"a wrapper that runs it elsewhere", notify, func(inst *Instance) { inst.Wrapper = "ssh build-box {command}" }, true, false},
		{"a wrapper that overrides notify", notify, func(inst *Instance) { inst.Wrapper = "{command} -c notify=[]" }, true, false},
		{"a wrapper that adds a prompt", notify, func(inst *Instance) { inst.Wrapper = "{command} 'reply pong'" }, true, false},
		{"a wrapper with shell syntax", notify, func(inst *Instance) { inst.Wrapper = "{command} --yolo; rm -f x" }, true, false},
		{"SSH", notify, func(inst *Instance) { inst.SSHHost = "build-box" }, true, false},
		// The builder resumes a bound id only when its rollout is on disk.
		{"resuming a conversation", notify, func(inst *Instance) {
			const sid = "019a0000-0000-7000-8000-00000000abcd"
			writeCodexRollout(t, os.Getenv("CODEX_HOME"), sid)
			inst.CodexSessionID = sid
		}, true, false},
		{"a bound id with no rollout starts fresh", notify, func(inst *Instance) {
			inst.CodexSessionID = "019a0000-0000-7000-8000-00000000dead"
		}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := isolatedHomeDir(t)
			codexHome := filepath.Join(home, "codex-home")
			if err := os.MkdirAll(codexHome, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", codexHome)
			if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(c.config), 0o600); err != nil {
				t.Fatal(err)
			}
			projectPath := filepath.Join(home, "project")
			if err := os.MkdirAll(projectPath, 0o755); err != nil {
				t.Fatal(err)
			}
			inst := NewInstanceWithTool("codex-kickoff", projectPath, "codex")
			inst.ID = "codex-kickoff-1"
			if c.setup != nil {
				c.setup(inst)
			}
			inst.buildCodexCommand("codex")
			if c.kickoff {
				inst.MarkKickoffPending()
			}
			at := time.Now()
			noteFreshStart(inst, at)
			tok, ok := readFreshStartToken(inst.ID)
			if ok != c.token || (ok && (!tok.At.Equal(at) || tok.Codex == nil || tok.Kickoff != c.kickoff)) {
				t.Fatalf("token %v %+v, want token=%v kickoff=%v", ok, tok, c.token, c.kickoff)
			}
			// Both notes are used once.
			if inst.launchesFresh.Load() || inst.kickoffPending.Load() {
				t.Fatal("noteFreshStart consumes the builder's note and the kickoff mark")
			}
		})
	}
}
