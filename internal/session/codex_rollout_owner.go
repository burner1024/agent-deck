package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

func (i *Instance) verifiedCodexThread(id string) string {
	if id == "" || i.validateCodexBinding(id) != nil {
		return ""
	}
	return id
}

// A pane can briefly hold unrelated rollouts open. Even its writer lock
// precedes the first turn, when the identity instructions become readable.
func (i *Instance) validateCodexBinding(id string) error {
	if !IsCodexCompatible(i.Tool) || !i.CodexRolloutIsResolvableLocally() {
		return fmt.Errorf("cannot verify a local Codex rollout for %q", i.ID)
	}
	if !codexSessionIDPattern.MatchString(id) {
		return fmt.Errorf("invalid Codex thread id %q", id)
	}
	matches, err := exactCodexRolloutMatches(id, i.getCodexHomeDir())
	if err != nil {
		return err
	}
	path, err := uniqueRegularArtifact(matches, "rollout for "+id)
	if err != nil {
		return err
	}
	return checkCodexOwner(path, id, i.EffectiveWorkingDir(), i.ID)
}

func checkCodexOwner(path, id, cwd, owner string) error {
	head, ok := readCodexRolloutHead(path)
	if !ok || head.Subagent || head.ID != id {
		return fmt.Errorf("invalid Codex rollout metadata for %q", id)
	}
	if cwd == "" || canonicalDir(head.Cwd) != canonicalDir(cwd) {
		return fmt.Errorf("Codex rollout %s cwd %q differs from session %s path %q", id, head.Cwd, owner, cwd)
	}
	if owner == "" || !codexInstructionsName(path, owner) {
		return fmt.Errorf("Codex rollout %s instructions do not identify session %s", id, owner)
	}
	return nil
}

// Only the opening instructions count. A quoted prompt in a later turn,
// a parent session id or a partial match must never authorize a binding.
func codexInstructionsName(path, owner string) bool {
	f, err := os.Open(path) // #nosec G304 -- rollout selected under the instance's Codex home
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 4<<20))
	sc.Buffer(nil, 4<<20)
	found := false
	for sc.Scan() {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				Type      string `json:"type"`
				Role      string `json:"role"`
				Developer string `json:"developer_instructions"`
				Content   []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &row) != nil {
			return false
		}
		p := row.Payload
		var instructions []string
		switch row.Type {
		case "session_meta", "turn_context":
			instructions = append(instructions, p.Developer)
		case "response_item":
			// The opening is the run of developer-role items. Codex writes an
			// additional_tools item (role developer, no text) ahead of the
			// developer messages, so only a non-developer item ends it.
			if p.Role != "developer" {
				return found
			}
			if p.Type != "message" {
				continue
			}
			for _, item := range p.Content {
				if item.Type == "input_text" {
					instructions = append(instructions, item.Text)
				}
			}
		}
		for _, block := range instructions {
			for line := range strings.SplitSeq(block, "\n") {
				if value, ok := strings.CutPrefix(strings.TrimSpace(line), "- session id: "); ok {
					if value != owner {
						return false
					}
					found = true
				}
			}
		}
	}
	return found && sc.Err() == nil
}
