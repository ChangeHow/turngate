package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

func TestManagedUpgrade(t *testing.T) {
	const pid = 42
	for _, scenario := range []string{"old Host", "wrong PID", "other installer", "rejected", "wrong build", "manifest failure", "applied"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			devices := devicekey.Dir(filepath.Join(root, "devices"))
			bin := filepath.Join(root, "bin")
			if os.Chmod(root, 0700) != nil || os.Mkdir(bin, 0700) != nil || os.Mkdir(string(devices), 0700) != nil {
				t.Fatal("could not create private installation")
			}
			var status atomic.Value
			status.Store("worker-v1 4 initial")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				if ok, err := devices.Check(key); err != nil || !ok || r.URL.RequestURI() != "/v1/models?configured=1" {
					t.Error("expected a temporary authenticated receipt probe")
					w.WriteHeader(401)
					return
				}
				if scenario != "old Host" {
					w.Header().Set("Turngate-Upgrade", status.Load().(string))
				}
				fmt.Fprintf(w, `{"pid":%d,"revision":"","reloads":1}`, pid)
			}))
			defer srv.Close()
			i := installation{dir: root, Port: srv.Listener.Addr().(*net.TCPAddr).Port, Checksums: map[string]string{}}
			for name, text := range map[string]string{"bin/start.py": "launcher", "bin/turngate-host": "previous"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0700); err != nil {
					t.Fatal(err)
				}
				i.Checksums[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
			}
			const text = "candidate"
			src := filepath.Join(root, "new-host")
			staged := filepath.Join(bin, "turngate-host.next")
			settings := filepath.Join(root, "settings.json")
			raw, _ := json.Marshal(map[string]any{"checksums": i.Checksums, "local_port": i.Port, "extra": "preserved"})
			if os.WriteFile(settings, raw, 0600) != nil || os.WriteFile(src, []byte(text), 0700) != nil {
				t.Fatal("could not prepare upgrade")
			}
			if scenario == "other installer" {
				if err := os.WriteFile(staged, []byte("existing"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			manager := func() int {
				if scenario == "wrong PID" {
					return pid + 1
				}
				return pid
			}
			notified := false
			backup, err := i.upgrade(src, manager, func() error {
				notified = true
				if lock, err := i.lockSettings(); err == nil {
					lock.Close()
					t.Fatal("concurrent account editor acquired lock")
				}
				b, err := os.ReadFile(staged)
				if err != nil || string(b) != text || i.verifyFiles() != nil {
					t.Fatal("installation changed before candidate acceptance")
				}
				result := fmt.Sprintf("%x", sha256.Sum256(b))
				switch scenario {
				case "rejected":
					result = "rejected"
				case "wrong build":
					result = strings.Repeat("0", 64)
				case "manifest failure":
					files, _ := filepath.Glob(filepath.Join(root, "upgrade.*", "settings.new"))
					if len(files) != 1 || os.Remove(files[0]) != nil {
						t.Fatal("could not inject manifest installation failure")
					}
				}
				status.Store("worker-v1 5 " + result)
				return nil
			})
			if notified != (scenario != "old Host" && scenario != "wrong PID" && scenario != "other installer") {
				t.Fatal("incorrect signal decision")
			}
			if list, err := devices.List(); err != nil || len(list) != 0 {
				t.Fatal("temporary verification credential not revoked")
			}
			if b, err := os.ReadFile(staged); scenario == "other installer" {
				if err != nil || string(b) != "existing" {
					t.Fatal("overwrote a different staged upgrade")
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("candidate left behind")
			}
			got, readErr := os.ReadFile(settings)
			if scenario != "applied" {
				if err == nil || readErr != nil || string(got) != string(raw) || i.verifyFiles() != nil {
					t.Fatal("failed upgrade changed the installed version or its manifest")
				}
				return
			}
			var installed installation
			installed.dir = root
			var cfg map[string]any
			if err != nil || readErr != nil || json.Unmarshal(got, &installed) != nil || installed.verifyFiles() != nil ||
				installed.Checksums["bin/turngate-host"] != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) ||
				json.Unmarshal(got, &cfg) != nil || cfg["extra"] != "preserved" {
				t.Fatal("accepted upgrade was not installed with matching checksums and existing settings")
			}
			old, e1 := os.ReadFile(filepath.Join(backup, "turngate-host"))
			manifest, e2 := os.ReadFile(filepath.Join(backup, "settings.json"))
			if e1 != nil || e2 != nil || string(old) != "previous" || string(manifest) != string(raw) {
				t.Fatal("rollback pair missing")
			}
		})
	}
}
