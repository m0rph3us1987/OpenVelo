package main

import (
	"context"
	"testing"
	"time"

	"agent-cli/internal/config"
	"agent-cli/internal/llm"
)

func TestLLMClientsPerRole(t *testing.T) {
	cfg := &config.Config{
		APIBase: "https://global/v1", APIKey: "gk", APIType: "auto", Provider: "openai",
		Phases: map[string]config.PhaseLLM{
			"BLUEPRINT": llm.Endpoint{Model: "plan", Kind: "azure_openai", Dialect: "openai_responses", BaseURL: "https://az", APIKey: "bk"}.Normalized(),
			"REVIEW":    llm.Endpoint{Provider: "kilo", BaseURL: "https://rev/v1"}.Normalized(),
		},
	}
	l := &llmClients{cfg: cfg}
	if l.RoleModel("planner") != "plan" || l.RoleModel("reviewer") != "" || l.RoleModel("implementer") != "" {
		t.Fatal("RoleModel")
	}
	coord := l.For("coordinator", "plan", time.Minute).(*llm.Client)
	if !coord.Responses || coord.URL != "https://az/openai/v1/responses" || coord.Auth == nil || coord.Model != "plan" || coord.IdleTimeout != time.Minute {
		t.Fatalf("coordinator client %+v", coord)
	}
	if l.For("planner", "plan", time.Minute) != coord {
		t.Fatal("same endpoint tuple must share the client")
	}
	if l.For("planner", "plan", 0) == coord {
		t.Fatal("different idle timeout must not share the client")
	}
	rev := l.For("reviewer", "kilo/rev-model", 0).(*llm.Client)
	if rev.Responses || rev.URL != "https://rev/v1/chat/completions" || rev.Model != "rev-model" {
		t.Fatalf("reviewer client %+v", rev)
	}
	impl := l.For("implementer", "gpt-x", 0).(*llm.Client)
	if impl.URL != "https://global/v1/chat/completions" || impl.Auth == nil || impl.Model != "gpt-x" {
		t.Fatalf("implementer client %+v", impl)
	}

	none := &llmClients{cfg: &config.Config{Phases: map[string]config.PhaseLLM{"REVIEW": {BaseURL: "https://r"}}}}
	if _, err := none.For("implementer", "m", 0).Chat(context.Background(), llm.Request{}, llm.Sinks{}); err == nil {
		t.Fatal("missing endpoint must fail on use")
	}
}
