package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
	"github.com/ChangeHow/turngate/host/internal/gateway"
	"github.com/ChangeHow/turngate/host/internal/server"
)

func main() {
	if len(os.Args) > 1 && !(len(os.Args) == 2 && server.IsWorker()) {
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
	if server.IsWorker() {
		// Do not pass either private channel to a Keychain subprocess.
		syscall.CloseOnExec(3)
		syscall.CloseOnExec(4)
	} else if err := diagnostics.UseDirectory(os.Getenv("GATEWAY_LOG_DIR")); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, err := gateway.New(os.Getenv)
	if err != nil {
		diagnostics.Log.Fatal(err)
	}
	if !server.IsWorker() {
		h.RecoverAnalysis()
	}
	err = server.Run(ctx, os.Getenv, h)
	if err != nil {
		diagnostics.Log.Fatal(err)
	}
}
