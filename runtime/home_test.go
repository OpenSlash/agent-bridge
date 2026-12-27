package remote

import (
	"path/filepath"
	"testing"
)

// setHome makes dir the user's home for the length of the test, on every
// system and whatever the developer's own settings are.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
}

// The CLIs keep their conversations where these settings say.
func TestConversationsInACustomFolder(t *testing.T) {
	setHome(t, t.TempDir())
	codex, claude, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	rollout := filepath.Join(codex, "sessions", "2026", "12", "27", "rollout-"+testThread+".jsonl")
	transcript := filepath.Join(claude, "projects", encodeClaudeProjectPath(cwd), claudeSession+".jsonl")
	writeFile(t, rollout, `{"type":"session_meta","payload":{"id":"`+testThread+`"}}`)
	writeFile(t, transcript, "{}")
	if got, err := findCodexRolloutPath(testThread); err != nil || got != rollout {
		t.Errorf("Codex: %q, %v", got, err)
	}
	if got, err := findClaudeTranscriptPath(claudeSession, cwd); err != nil || got != transcript {
		t.Errorf("Claude: %q, %v", got, err)
	}
	if got, _, ok, err := findRecentClaudeTranscriptSession(cwd, 0); err != nil || !ok || got != claudeSession {
		t.Errorf("Claude, latest: %q %v %v", got, ok, err)
	}
}
