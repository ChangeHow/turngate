package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChangeHow/turngate/host/internal/gateway"
	"github.com/ChangeHow/turngate/host/internal/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, err := gateway.New(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	if err := server.Run(ctx, os.Getenv, h); err != nil {
		log.Fatal(err)
	}
}
