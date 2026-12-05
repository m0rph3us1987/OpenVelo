package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"agent-cli/internal/config"
	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/events"
	"agent-cli/internal/job"
	"agent-cli/internal/mcp"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/server"
	"agent-cli/internal/session"
	"agent-cli/internal/tokenlog"
)

// serve runs the agent as the OpenVelo agent container: it waits for the
// orchestrator's handshake on the WebSocket, runs that one job and exits.
func serve(cfg *config.Config) int {
	bus := events.NewBus(0)
	out := &events.Writer{Bus: bus, Type: events.Stdout, Tee: os.Stdout}
	bus.AddFlusher(out)
	ui := &orchestrator.UI{Out: out, Events: bus, Agent: "agent"}
	var finished atomic.Bool // the job reported its outcome
	exit := func(code int) {
		out.Flush()
		time.Sleep(time.Second) // let the socket deliver the last messages
		os.Exit(code)
	}

	fmt.Fprintf(out, "--- agent-cli (server mode) ---\nListening on port: %d\nJob ID: %s\nPipeline: %s\n", cfg.Port, cfg.JobID, cfg.Pipeline)
	// gbfs mode needs a working gbfs binary (and FUSE); fail at startup like
	// the legacy agent instead of failing the job later. Clone mode doesn't.
	if mode := job.ResolveRepoMode(cfg.RepoMode, cfg.SharedRepoPath); mode == job.RepoModeGbfs {
		path, version, err := job.CheckGbfs()
		if err != nil {
			fmt.Fprintf(out, "[startup] FATAL: agent requires gbfs (repository mode gbfs, shared repository %s) but it is not available. %v\n", cfg.SharedRepoPath, err)
			out.Flush()
			return 1
		}
		if version != "" {
			path += ", v" + version
		}
		fmt.Fprintf(out, "[startup] gbfs OK (%s)\n", path)
	} else {
		fmt.Fprintf(out, "Repository mode: %s\n", mode)
	}
	// MCP servers start in the background: the orchestrator gives up if the
	// port isn't open within ~10s. The job waits for them.
	var mgr *mcp.Manager
	mcpReady := make(chan struct{})
	go func() {
		mgr = startMCP(cfg, ui)
		close(mcpReady)
	}()
	defer func() {
		select {
		case <-mcpReady:
			mgr.Close()
		default:
		}
	}()

	clients := &llmClients{cfg: cfg}
	store, err := session.NewStore(cfg.StateDir)
	if err != nil {
		ui.Warn("session store unavailable (%v); transcripts are not recorded", err)
		store = nil
	}
	persona := orchestrator.LoadPersona(cfg.PersonalityPath)

	jobCtx, cancelJob := context.WithCancel(context.Background())
	defer cancelJob()
	var current atomic.Pointer[job.Job]
	// A job's roles take their phase (endpoint, context window) from its
	// workflow.
	clients.phase = func(role string) string {
		if j := current.Load(); j != nil {
			return j.RolePhase(role)
		}
		return config.PhaseFor(role)
	}

	// runJob runs the handshake's job to completion, reports it and exits.
	runJob := func(c job.Config) {
		if c.AgentMaxTimeout <= 0 {
			c.AgentMaxTimeout = cfg.MaxTimeout // the handshake wins; it also sets the heartbeat period
		}
		idle := time.Duration(c.AgentMaxTimeout) * time.Second // max wait for LLM output
		tlog := openTokenLog(cfg, ui)
		j := job.New(c, job.Options{
			JobID:               cfg.JobID,
			RepoPath:            cfg.Workdir,
			Pipeline:            cfg.Pipeline, // "agent" or "tester"
			MaxRetries:          cfg.MaxRetries,
			MaxSubagents:        cfg.MaxSubagents,
			CoordinatorMaxSteps: cfg.CoordinatorMaxSteps,
			SubagentMaxSteps:    cfg.SubagentMaxSteps,
			DefaultModel:        cfg.Model,
			Provider:            cfg.Provider,
			LLM:                 func(role, model string) orchestrator.Chatter { return clients.For(role, model, idle) },
			RoleModel:           clients.RoleModel,
			NewCompactor: func(role string) *ctxengine.Compactor {
				return newCompactorFor(cfg, clients.phaseOf(role))
			},
			Persona:                persona,
			ExtraTools:             mgr.Tools(),
			MCPDeny:                cfg.MCPDeny,
			Vision:                 cfg.Vision,
			Store:                  store,
			TokenLog:               tlog,
			KeepCoordinatorHistory: !cfg.StageReset,
			Bus:                    bus,
			Out:                    out,
			Verbose:                cfg.Verbose,
			ShowReasoning:          cfg.ShowReasoning,
			RepoAPIBase:            cfg.RepoAPIBase,
			CmdTimeout:             cfg.CmdTimeout,
			RepoMode:               cfg.RepoMode,
			SharedRepoPath:         cfg.SharedRepoPath,
			// Operator overrides of the tester workflow roles' max_steps.
			TesterStepLimit: cfg.TesterStepLimit,
		})
		current.Store(j)
		o := j.Run(jobCtx)
		_ = tlog.Close()
		out.Flush()
		finished.Store(true)
		bus.Publish(events.Finish, finishData(o))
		exit(0)
	}

	srv := &server.Server{Bus: bus, JobID: cfg.JobID}
	srv.Handlers = server.Handlers{
		Handshake: func(c job.Config) error {
			bus.AddSecret(c.RepoPAT)
			fmt.Fprintln(out, "Handshake received. Starting the job.")
			go func() {
				select {
				case <-mcpReady:
				default:
					fmt.Fprintln(out, "Waiting for the MCP servers to start...")
					<-mcpReady
				}
				runJob(c)
			}()
			return nil
		},
		Checkpoint: func() {
			if j := current.Load(); j != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				if err := j.Checkpoint(ctx); err != nil {
					fmt.Fprintf(out, "Checkpoint failed: %v\n", err)
				}
				cancel()
			}
			out.Flush()
			bus.Publish(events.CheckpointDone, nil)
		},
		Message: func(text string) {
			if j := current.Load(); j != nil {
				j.Send(text)
			}
		},
		Cancel: func() {
			fmt.Fprintln(out, "Cancel requested. Stopping the job.")
			cancelJob()
		},
		Disconnected: func() {
			if finished.Load() {
				os.Exit(0) // the orchestrator closes the socket after "finish"
			}
			fmt.Fprintln(out, "Orchestrator disconnected. Shutting down agent.")
			cancelJob()
			out.Flush()
			os.Exit(1)
		},
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		fmt.Fprintln(out, "Signal received. Shutting down agent.")
		cancelJob()
		out.Flush()
		os.Exit(143)
	}()

	ln, err := net.Listen("tcp", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "listen:", err)
		return 1
	}
	fmt.Fprintf(out, "Agent WebSocket server listening on port %d (SSE at /events)\n", cfg.Port)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "server:", err)
		return 1
	}
	return 0
}

// openTokenLog opens the job's per-request token log (AGENT_TOKEN_LOG,
// default <state dir>/tokens-<job id>.jsonl, "off" = report only).
func openTokenLog(cfg *config.Config, ui *orchestrator.UI) *tokenlog.Log {
	path := cfg.TokenLog
	switch strings.ToLower(path) {
	case "off", "none", "false", "0":
		path = ""
	case "":
		path = filepath.Join(cfg.StateDir, "tokens-"+cfg.JobID+".jsonl")
	}
	l, err := tokenlog.Open(path)
	if err != nil {
		ui.Warn("token log %s unavailable (%v); only the end-of-job report is kept", path, err)
	}
	return l
}

// finishData builds the terminal "finish" frame from a job outcome. The
// tester fields (verdict, summary, passed_tests) use the legacy tester's
// names: the orchestrator forwards them and the web-ui creates the fix
// job when verdict is "fail".
func finishData(o job.Outcome) map[string]any {
	data := map[string]any{"status": o.Status}
	if o.Branch != "" {
		data["branch"] = o.Branch
	}
	if o.Error != "" {
		data["error"] = o.Error
		data["maxRetriesReached"] = o.MaxRetriesReached
	}
	if o.Result != "" {
		data["result"] = o.Result
	}
	if o.Verdict != "" {
		data["verdict"] = o.Verdict
	}
	if o.Summary != "" {
		data["summary"] = o.Summary
	}
	if o.PassedTests != "" {
		data["passed_tests"] = o.PassedTests
	}
	return data
}
