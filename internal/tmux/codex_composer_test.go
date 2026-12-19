package tmux

import "testing"

func TestCodexRuledComposer(t *testing.T) {
	const rule = "────────────────────────────────────────────────\n"
	const composer = rule + "› Ask Codex to do anything\n" + rule + "  model \u00b7 ~\n  \u2190 for agents \u00b7 ? for shortcuts\n"
	const live = "◦ Working (47s \u2022 esc to interrupt)\n"
	d := NewPromptDetector("codex")
	for _, content := range []string{live + "\n" + composer, live + "  └ Tip: Use /recap\n\n" + composer} {
		if d.HasPrompt(content) || !CodexTurnRunning(content) {
			t.Errorf("working pane classified as prompt=%v, running=%v", d.HasPrompt(content), CodexTurnRunning(content))
		}
	}
	if !d.HasPrompt(live + "─ Worked for 1m ─\n\n" + composer) {
		t.Error("quoted status above a completed turn hid the prompt")
	}
}
