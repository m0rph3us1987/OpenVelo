// mcp-echo is a minimal MCP server for testing the agent's MCP client.
//
//	mcp-echo                 serve over stdio
//	mcp-echo -http :8080     serve Streamable HTTP at /mcp and legacy SSE at /sse
package main

import (
	"flag"
	"log"
	"net/http"
	"os"

	"agent-cli/internal/mcp/mcptest"
)

func main() {
	addr := flag.String("http", "", "listen address for HTTP transports (default: stdio)")
	certFile := flag.String("tls-cert", "", "TLS certificate (enables https)")
	keyFile := flag.String("tls-key", "", "TLS key")
	flag.Parse()

	if *addr == "" {
		if err := mcptest.ServeStdio(os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcptest.StreamableHandler(false))
	mux.Handle("/mcp-sse", mcptest.StreamableHandler(true))
	legacy := mcptest.LegacySSEHandler()
	mux.Handle("/sse", legacy)
	mux.Handle("/messages", legacy)
	log.Printf("mcp-echo listening on %s (/mcp, /mcp-sse, /sse)", *addr)
	var err error
	if *certFile != "" {
		err = http.ListenAndServeTLS(*addr, *certFile, *keyFile, mux)
	} else {
		err = http.ListenAndServe(*addr, mux)
	}
	log.Fatal(err)
}
