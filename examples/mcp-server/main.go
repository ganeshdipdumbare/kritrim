// MCP server: serve an agent's tools over stdio, for Claude Code or any MCP
// client. Register it with:
//
//	go build -o /tmp/kritrim-mcp ./examples/mcp-server
//	claude mcp add kritrim-math /tmp/kritrim-mcp
//
// Pass -http 127.0.0.1:8090 to serve Streamable HTTP instead.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"

	"github.com/ganeshdipdumbare/kritrim"
	"github.com/ganeshdipdumbare/kritrim/mcpserver"
)

func main() {
	addr := flag.String("http", "", "serve Streamable HTTP on this address instead of stdio")
	flag.Parse()

	add := kritrim.NewTool("add", "Add two integers", func(ctx context.Context, in struct {
		A int `json:"a" desc:"first number"`
		B int `json:"b" desc:"second number"`
	}) (int, error) {
		return in.A + in.B, nil
	})
	a, err := kritrim.New(kritrim.Config{Model: kritrim.Mock(), Tools: []kritrim.Tool{add, kritrim.Time()}})
	if err != nil {
		log.Fatal(err)
	}
	defer a.Close()
	srv, err := mcpserver.New(a, mcpserver.Config{Name: "kritrim-math", Version: "1.0.0"})
	if err != nil {
		log.Fatal(err)
	}
	if *addr != "" {
		log.Printf("serving MCP on http://%s", *addr)
		log.Fatal(http.ListenAndServe(*addr, srv))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// stdout carries the protocol, so logs go to stderr.
	log.SetOutput(os.Stderr)
	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
