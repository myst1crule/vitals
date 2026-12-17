package config

import "testing"

// The documented example must load as is.
func TestExampleConfigLoads(t *testing.T) {
	c, err := Load("../../vitals.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !c.AI.Enabled || c.AI.Provider != "anthropic" || c.AI.Model == "" || c.AI.MaxSteps != 40 || !On(c.AI.MCP.Enabled, false) {
		t.Errorf("ai settings: %+v", c.AI)
	}
}

func TestAIDefaultsWithoutFile(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !c.AI.Enabled || c.AI.Effort != "high" || c.AI.MinRole != "viewer" || !c.AI.Functions {
		t.Errorf("defaults: %+v", c.AI.Settings)
	}
}
