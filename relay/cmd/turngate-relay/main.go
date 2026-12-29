package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChangeHow/turngate/relay/internal/relay"
)

func address(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func run() error {
	r, err := relay.New(os.Getenv("RELAY_KEY"))
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(os.Getenv("RELAY_CERT"), os.Getenv("RELAY_KEY_FILE"))
	if err != nil {
		return errors.New("invalid RELAY_CERT or RELAY_KEY_FILE")
	}
	control, err := net.Listen("tcp", address("RELAY_CONTROL_ADDR", "127.0.0.1:9174"))
	if err != nil {
		return errors.New("relay control listener unavailable")
	}
	data, err := net.Listen("tcp", address("RELAY_DATA_ADDR", "127.0.0.1:9175"))
	if err != nil {
		control.Close()
		return errors.New("relay data listener unavailable")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	status := make(chan os.Signal, 1)
	signal.Notify(status, syscall.SIGUSR1)
	defer signal.Stop(status)
	if address("RELAY_CONTROL_ADDR", "") == "127.0.0.1:0" || address("RELAY_DATA_ADDR", "") == "127.0.0.1:0" {
		fmt.Fprintln(os.Stderr, "relay listening on", control.Addr(), data.Addr())
	}
	go func() {
		for {
			select {
			case <-status:
				s := r.Stats()
				fmt.Fprintln(os.Stderr, s.Active, s.UpBytes, s.DownBytes, s.Disconnected, s.RTT.Microseconds())
			case <-ctx.Done():
				return
			}
		}
	}()
	if err := r.Serve(ctx, control, data, cert); err != nil && ctx.Err() == nil {
		return errors.New("relay listener stopped")
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
