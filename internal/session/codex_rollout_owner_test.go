package session

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func ownedCodexRollout(t *testing.T, inst *Instance, id string) string {
	t.Helper()
	instruction := fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":%q}]}}`, "# agent-deck session context\n- session id: "+inst.ID+"\n- title: worker")
	return writeRollout(t, inst.getCodexHomeDir(), id, inst.EffectiveWorkingDir(), "", instruction, time.Now())
}

func TestCodexBindingSharedDirectory(t *testing.T) {
	a, home := newCodexGateInstance(t)
	b := NewInstanceWithTool("sibling", a.ProjectPath, "codex")
	first, second := uniqueSID(t), uniqueSID(t)
	ownedCodexRollout(t, a, first)
	ownedCodexRollout(t, b, second)
	for _, tc := range []struct {
		inst       *Instance
		own, other string
	}{{a, first, second}, {b, second, first}} {
		i := tc.inst
		if got := i.queryCodexSession(nil); got != tc.own {
			t.Fatalf("%s scanned %q, want %q", i.ID, got, tc.own)
		}
		if got := i.verifiedCodexThread(tc.other); got != "" {
			t.Fatalf("probe adopted %q", got)
		}
		if err := i.bindCodexSessionFromHook(tc.other, "thread.started"); err == nil {
			t.Fatal("hook adopted sibling")
		}
		if _, _, err := SetField(i, FieldCodexSessionID, tc.own, nil); err != nil {
			t.Fatal(err)
		}
		before := i.CodexDetectedAt
		if _, _, err := SetField(i, FieldCodexSessionID, tc.other, nil); err == nil || i.CodexSessionID != tc.own || i.CodexDetectedAt != before {
			t.Fatal("repair accepted sibling or changed binding")
		}
	}
	for _, line := range []string{"- parent session id: " + a.ID, "- session id: " + a.ID + "0", ""} {
		id := uniqueSID(t)
		writeRollout(t, home, id, a.ProjectPath, "", fmt.Sprintf(`{"type":"turn_context","payload":{"developer_instructions":%q}}`, line)+"\n"+fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"- session id: %s"}]}}`, a.ID), time.Now())
		if _, _, err := SetField(a, FieldCodexSessionID, id, nil); err == nil || a.queryCodexSession(nil) != first {
			t.Fatalf("accepted unrelated instructions %q", line)
		}
	}
	a.CodexSessionID = second
	siblingPath := codexRolloutPathInHome(second, home)
	stubCodexPaneOpenPaths(t, []string{siblingPath}, nil)
	if path := CodexLiveRolloutPath(a, nil); path != "" {
		t.Fatalf("resolved sibling path %s", path)
	}
	if err := a.Restart(); err == nil || !strings.Contains(err.Error(), a.ID) {
		t.Fatalf("restart with sibling: %v", err)
	}
	if _, err := a.getCodexLastResponse(); err == nil {
		t.Fatal("read sibling output")
	}
}

func TestCodexRestartRefusesForeignDirectory(t *testing.T) {
	inst, _ := newCodexGateInstance(t)
	id := uniqueSID(t)
	other := inst.ProjectPath
	ownedCodexRollout(t, inst, id)
	inst.ProjectPath = t.TempDir()
	if _, _, err := SetField(inst, FieldCodexSessionID, id, nil); err == nil {
		t.Fatal("repair accepted another directory")
	}
	inst.CodexSessionID = id
	err := inst.Restart()
	if err == nil || !strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), inst.ProjectPath) {
		t.Fatalf("restart error = %v", err)
	}
}

// Codex writes an additional_tools item (role developer) before the developer
// messages; the identity line after it still verifies the binding, and a user
// message after it still does not.
func TestCodexBindingAfterAdditionalTools(t *testing.T) {
	inst, home := newCodexGateInstance(t)
	tools := `{"type":"response_item","payload":{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions"}]}}`
	message := func(role string) string {
		return fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":%q,"content":[{"type":"input_text","text":%q}]}}`,
			role, "# agent-deck session context\n- session id: "+inst.ID+"\n- title: worker")
	}
	owned := uniqueSID(t)
	writeRollout(t, home, owned, inst.ProjectPath, "", tools+"\n"+message("developer"), time.Now())
	if got := inst.verifiedCodexThread(owned); got != owned {
		t.Fatalf("verifiedCodexThread(%q) = %q after additional_tools, want the owned thread", owned, got)
	}
	quoted := uniqueSID(t)
	writeRollout(t, home, quoted, inst.ProjectPath, "", tools+"\n"+message("user"), time.Now())
	if got := inst.verifiedCodexThread(quoted); got != "" {
		t.Fatalf("verifiedCodexThread(%q) = %q from a user message, want none", quoted, got)
	}
}
