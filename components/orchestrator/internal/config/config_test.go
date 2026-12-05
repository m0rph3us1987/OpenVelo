package config

import "testing"

func TestProjectConfigCannotReplaceLaunchIdentity(t *testing.T) {
	id := int64(7)
	c := &GlobalConfig{ProjectID: &id, WorkerToken: "launch-secret", RepoURL: "original"}
	if err := c.ApplyProjectConfig(ProjectConfig{ID: 8, RepoURL: "foreign"}); err == nil {
		t.Fatal("accepted foreign configuration")
	}
	if c.RepoURL != "original" || *c.ProjectID != 7 || c.WorkerToken != "launch-secret" {
		t.Fatal("rejected configuration mutated launch state")
	}
	if err := c.ApplyProjectConfig(ProjectConfig{ID: 7, RepoURL: "https://example.test/repo"}); err != nil {
		t.Fatal(err)
	}
	if *c.ProjectID != 7 || c.WorkerToken != "launch-secret" {
		t.Fatal("configuration replaced launch credentials")
	}
}

func TestApplyProjectConfigLLMPhases(t *testing.T) {
	id := int64(7)
	c := &GlobalConfig{ProjectID: &id}
	phases := map[string]LLMEndpoint{"execution": {Model: "gpt-x", APIKey: "sk"}}
	if err := c.ApplyProjectConfig(ProjectConfig{ID: 7, LLMPhases: phases}); err != nil {
		t.Fatal(err)
	}
	phases["review"] = LLMEndpoint{Model: "later"}
	snap := c.GetSnapshot()
	if len(snap.LLMPhases) != 1 || snap.LLMPhases["execution"].Model != "gpt-x" {
		t.Fatalf("LLMPhases = %#v", snap.LLMPhases)
	}
	if err := c.ApplyProjectConfig(ProjectConfig{ID: 7}); err != nil {
		t.Fatal(err)
	}
	if c.LLMPhases != nil {
		t.Fatalf("reconfigure without llm_phases should clear them, got %#v", c.LLMPhases)
	}
}
