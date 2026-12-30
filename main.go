// Command icloud-mcp gives Claude access to one iCloud mailbox through a remote MCP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

func main() {
	log.SetFlags(0)
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "setup":
		err = setup()
	case "version", "--version":
		fmt.Println("icloud-mcp", version)
	default:
		fmt.Println("Usage: icloud-mcp [serve | setup | version]")
		if cmd != "help" && cmd != "--help" {
			os.Exit(2)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	cfg, err := loadConfig(configPath())
	if err != nil {
		return fmt.Errorf("read settings: %w. Run: sudo icloud-mcp setup", err)
	}
	stateDir := os.Getenv("STATE_DIRECTORY")
	if stateDir == "" {
		stateDir = "/var/lib/icloud-mcp"
	}
	auth, err := newAuthServer(stateDir, cfg.PublicURL, cfg.LoginHash)
	if err != nil {
		return fmt.Errorf("read sign-in state: %w", err)
	}
	server, err := newMCPServer(newMailbox(cfg), cfg.AllowWrite)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	auth.routes(mux)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	mux.Handle("/mcp", auth.protect(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20,
		// The reverse proxy is on localhost with a public Host header. Every request here already carries a token.
		DisableLocalhostProtection: true,
	})))

	srv := &http.Server{
		Addr: fmt.Sprintf("127.0.0.1:%d", cfg.Port), Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 3 * time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Printf("icloud-mcp %s listening on %s, write=%t", version, srv.Addr, cfg.AllowWrite)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
