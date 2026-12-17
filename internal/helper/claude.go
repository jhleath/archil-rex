package helper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func readInstalledToken() string {
	raw, err := os.ReadFile(TokenProfilePath)
	if err != nil {
		return ""
	}
	return TokenPattern.FindString(string(raw))
}

func installToken(tok string) error {
	script := fmt.Sprintf("# Written by rex-dispatch: Claude Code's long-lived token.\nexport CLAUDE_CODE_OAUTH_TOKEN=%s\n", tok)
	if err := os.MkdirAll(filepath.Dir(TokenProfilePath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(TokenProfilePath, []byte(script), 0o600)
}

// FirstRun answers Claude's first-run questions in a ~/.claude.json and
// trusts the folder sessions start in.
func FirstRun(raw []byte) ([]byte, error) {
	cfg := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
	}
	cfg["hasCompletedOnboarding"] = true
	if _, ok := cfg["theme"]; !ok {
		cfg["theme"] = "dark"
	}
	projects, _ := cfg["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	home, _ := projects["/root"].(map[string]any)
	if home == nil {
		home = map[string]any{}
	}
	home["hasTrustDialogAccepted"] = true
	projects["/root"] = home
	cfg["projects"] = projects
	return json.MarshalIndent(cfg, "", "  ")
}

func answerFirstRunLocal() error {
	raw, err := os.ReadFile(ClaudeConfig)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := FirstRun(raw)
	if err != nil {
		return err
	}
	tmp := ClaudeConfig + ".rex-dispatch"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ClaudeConfig)
}
