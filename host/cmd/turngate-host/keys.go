package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

func keys(args []string, out io.Writer) error {
	if os.Getenv("GATEWAY_KEYS") != "" {
		return errors.New("use GATEWAY_KEY_DIR without static GATEWAY_KEYS")
	}
	dir := devicekey.Dir(os.Getenv("GATEWAY_KEY_DIR"))
	switch {
	case len(args) == 1 && args[0] == "list":
		devices, err := dir.List()
		if err != nil {
			return err
		}
		for _, d := range devices {
			if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", d.ID(), d.CreatedAt.Format(time.RFC3339), d.Label); err != nil {
				return err
			}
		}
		return nil
	case len(args) == 2 && (args[0] == "issue" || args[0] == "issue-local"):
		token, _, err := dir.Pair(args[1], args[0] == "issue-local")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, token)
		return err
	case len(args) == 2 && args[0] == "revoke":
		return dir.Revoke(args[1])
	default:
		return errors.New("usage: turngate-host keys list | issue LABEL | issue-local LABEL | revoke ID")
	}
}
