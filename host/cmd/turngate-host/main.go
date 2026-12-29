package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/diagnostics"
	"github.com/ChangeHow/turngate/host/internal/gateway"
	"github.com/ChangeHow/turngate/host/internal/server"
)

func main() {
	if len(os.Args) > 1 {
		var err error
		switch {
		case os.Args[1] == "keys":
			err = keys(os.Args[2:], os.Stdout)
		case os.Args[1] == "usage" && len(os.Args) == 2:
			err = gateway.PrintUsage(os.Getenv("USAGE_FILE"), os.Stdout)
		default:
			log.Fatal("expected keys, usage or no arguments")
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := diagnostics.UseDirectory(os.Getenv("GATEWAY_LOG_DIR")); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	env := os.Getenv
	if service := env("GATEWAY_KEYCHAIN_SERVICE"); service != "" {
		profile, err := accounts.Read(service, accounts.Active)
		if err != nil || profile == (accounts.Profile{}) {
			diagnostics.Log.Fatal("managed provider credentials unavailable")
		}
		env = profile.Env(env)
	}
	h, err := gateway.New(env)
	if err != nil {
		diagnostics.Log.Fatal(err)
	}
	flush := h.StartDiagnostics()
	err = server.Run(ctx, env, h)
	flush()
	if err != nil {
		diagnostics.Log.Fatal(err)
	}
}
