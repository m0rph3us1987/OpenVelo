package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/config"
	"agent-cli/internal/llm"
	"agent-cli/internal/orchestrator"
)

// llmClients builds the LLM client of each agent role from its resolved
// endpoint (per-phase AGENT_LLM_<PHASE>_* or the global AGENT_API_*) and
// caches one client per endpoint tuple, so roles sharing an endpoint and
// model share the client (and its learned stream fallbacks).
type llmClients struct {
	cfg *config.Config
	// phase maps a role to its phase (nil = config.PhaseFor); jobs use
	// their workflow's roles (job.RolePhase).
	phase   func(role string) string
	mu      sync.Mutex
	clients map[clientKey]*llm.Client
}

type clientKey struct {
	ep   llm.Endpoint
	idle time.Duration
}

// RoleModel returns the phase model that overrides the handshake model of
// a role ("" without a phase model).
func (l *llmClients) RoleModel(role string) string {
	r, err := l.resolve(role)
	if err != nil {
		return ""
	}
	return r.Model
}

// For returns the client of a role for model (already resolved by the job;
// a phase without its own model strips its provider prefix from it).
func (l *llmClients) For(role, model string, idle time.Duration) orchestrator.Chatter {
	r, err := l.resolve(role)
	if err != nil {
		return errChatter{err}
	}
	ep := r.Endpoint
	if r.Phase != "" && ep.Model == "" && r.Provider != "" {
		model = strings.TrimPrefix(model, r.Provider+"/")
	}
	ep.Model = model
	key := clientKey{ep, idle}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.clients[key]; c != nil {
		return c
	}
	c, err := llm.NewClientForEndpoint(ep, idle)
	if err != nil {
		return errChatter{fmt.Errorf("LLM client for role %s: %w", role, err)}
	}
	if l.clients == nil {
		l.clients = map[clientKey]*llm.Client{}
	}
	l.clients[key] = c
	return c
}

// phaseOf returns the phase of a role.
func (l *llmClients) phaseOf(role string) string {
	if l.phase != nil {
		if ph := l.phase(role); ph != "" {
			return ph
		}
	}
	return config.PhaseFor(role)
}

// resolve returns the endpoint of a role's phase.
func (l *llmClients) resolve(role string) (config.RoleLLM, error) {
	return l.cfg.LLMForPhase(l.phaseOf(role), role)
}

// errChatter fails every request with a configuration error.
type errChatter struct{ err error }

func (e errChatter) Chat(context.Context, llm.Request, llm.Sinks) (*llm.Response, error) {
	return nil, e.err
}
