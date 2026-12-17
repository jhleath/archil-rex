package helper

import (
	"encoding/json"
	"testing"
)

func TestClaudeFirstRun(t *testing.T) {
	out, err := FirstRun([]byte(`{"theme":"light","projects":{"/root":{"x":1}},"other":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Onboarded bool                      `json:"hasCompletedOnboarding"`
		Theme     string                    `json:"theme"`
		Other     bool                      `json:"other"`
		Projects  map[string]map[string]any `json:"projects"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Onboarded || cfg.Theme != "light" || !cfg.Other {
		t.Errorf("settings not kept: %s", out)
	}
	if cfg.Projects["/root"]["hasTrustDialogAccepted"] != true || cfg.Projects["/root"]["x"] == nil {
		t.Errorf("project not trusted, or its settings lost: %s", out)
	}
	if _, err := FirstRun(nil); err != nil {
		t.Errorf("empty config: %v", err)
	}
}
