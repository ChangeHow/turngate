// Package diagnostics accepts only Turngate's fixed lifecycle messages and
// aggregate counters. Never redirect the process's stderr or HTTP logs here.
package diagnostics

import (
	"errors"
	"log"
	"os"
	"path/filepath"
)

var Log = log.New(os.Stderr, "", log.LstdFlags|log.LUTC)

// UseDirectory opts into a private, bounded log for unattended Hosts.
func UseDirectory(dir string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("GATEWAY_LOG_DIR must be an absolute private directory")
	}
	out := rotatingFile(filepath.Join(dir, "host.log"))
	if _, err := out.Write(nil); err != nil {
		return errors.New("Host diagnostics unavailable")
	}
	Log.SetOutput(out)
	return nil
}

// log.Logger serializes writes. Keep at most two 1 MiB files.
type rotatingFile string

func (name rotatingFile) Write(p []byte) (int, error) {
	path := string(name)
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return 0, os.ErrPermission
		}
		if info.Size()+int64(len(p)) > 1<<20 {
			if err := os.Rename(path, path+".1"); err != nil {
				return 0, err
			}
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(p)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return n, err
}
