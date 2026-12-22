package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/sidecar"
)

var (
	version   = "0.1.0"
	gitCommit = "unknown"
)

func main() {
	udsPath := flag.String("uds", "", "Unix domain socket path to listen on")
	authSecret := flag.String("auth-secret", "", "Required shared secret matched against X-PR-Internal-Secret")
	flag.Parse()

	if strings.TrimSpace(*udsPath) == "" {
		fmt.Fprintln(os.Stderr, `{"level":"fatal","event":"startup","msg":"--uds is required"}`)
		os.Exit(2)
	}
	if strings.TrimSpace(*authSecret) == "" {
		fmt.Fprintln(os.Stderr, `{"level":"fatal","event":"startup","msg":"--auth-secret is required"}`)
		os.Exit(2)
	}

	sidecar.ConfigureLogrus()

	srv := sidecar.NewServer(sidecar.ServerConfig{
		UDSPath:    strings.TrimSpace(*udsPath),
		AuthSecret: strings.TrimSpace(*authSecret),
		Version:    version,
		GitCommit:  gitCommit,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := srv.Serve(ctx); err != nil {
		sidecar.WriteJSONLog("error", "sidecar stopped with error", sidecar.LogFields{
			Event: "shutdown",
			Error: err.Error(),
		})
		os.Exit(1)
	}
}
