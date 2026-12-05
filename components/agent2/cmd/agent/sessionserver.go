package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"agent-cli/internal/config"
	"agent-cli/internal/orchestrator"
	"agent-cli/internal/sessionsrv"
)

// sessionServer runs the local session server (-session-server) until
// SIGINT/SIGTERM or until stdin reaches EOF (the parent process died).
// stdout carries only the "listening" line.
func sessionServer(cfg *config.Config) int {
	workdir, err := filepath.Abs(cfg.Workdir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-server:", err)
		return 2
	}
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "session-server:", err)
		return 2
	}
	var allow []string
	for _, p := range cfg.AllowPaths {
		if a, err := filepath.Abs(p); err == nil {
			allow = append(allow, a)
		}
	}
	srv := &sessionsrv.Server{
		Workdir:    workdir,
		AllowPaths: allow,
		System:     orchestrator.BuildSystemPrompt(orchestrator.LoadPersona(cfg.PersonalityPath), orchestrator.PromptOptions{Workdir: workdir}),
		Threshold:  cfg.CompactThreshold,
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-server:", err)
		return 1
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	fmt.Fprintf(os.Stdout, "session-server listening on http://%s\n", ln.Addr().String())

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdinClosed)
	}()

	code := 0
	select {
	case sig := <-sigs:
		slog.Info("session-server: shutting down", "signal", sig)
	case <-stdinClosed:
		slog.Info("session-server: stdin closed, shutting down")
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "session-server:", err)
			code = 1
		}
	}
	srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(ctx)
	return code
}
