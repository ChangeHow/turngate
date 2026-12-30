package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

func (i installation) requireAgent() error {
	if runtime.GOOS != "darwin" || !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*turngate[a-zA-Z0-9.-]*$`).MatchString(i.Label) ||
		i.Port < 1 || i.Port > 65535 {
		return errors.New("需要本机已安装的 Turngate macOS LaunchAgent")
	}
	return nil
}

func (i installation) lockSettings() (*os.File, error) {
	lock, err := os.Open(filepath.Join(i.dir, "settings.json"))
	if err != nil {
		return nil, errors.New("无法读取 Host 设置")
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		return nil, errors.New("已有另一个终端在管理账号或升级 Host")
	}
	return lock, nil
}

func (i installation) verifyFiles() error {
	for _, required := range []string{"bin/turngate-host", "bin/start.py"} {
		if i.Checksums[required] == "" {
			return errors.New("Host 安装信息不完整")
		}
	}
	for name, hash := range i.Checksums {
		path := filepath.Join(i.dir, name)
		info, err := os.Lstat(path)
		if !filepath.IsLocal(name) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("Host 安装文件或权限异常，已取消切换")
		}
		data, err := os.ReadFile(path)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != hash {
			return errors.New("Host 安装校验失败，已取消切换")
		}
	}
	return nil
}

var agentPID = regexp.MustCompile(`(?m)^\s*pid = ([0-9]+)\s*$`)

func (i installation) launch(action ...string) ([]byte, error) {
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), i.Label)
	return exec.Command("/bin/launchctl", append(action, target)...).Output()
}

func (i installation) pid() int {
	out, err := i.launch("print")
	if match := agentPID.FindSubmatch(out); err == nil && match != nil {
		if pid, err := strconv.Atoi(string(match[1])); err == nil {
			return pid
		}
	}
	return 0
}

func (i installation) readLocal(path, token string, dst any) http.Header {
	client := http.Client{
		Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(i.Port)+path, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(dst) != nil {
		return nil
	}
	return res.Header
}

type receipt struct {
	Revision *string
	Reloads  uint64
	PID      int
	Upgrade  string `json:"-"`
	Data     []struct{ ID string }
}

// A random revision distinguishes credential-only updates with identical
// model IDs. This is a local, authenticated read, never a reload endpoint.
func (i installation) receipt(token string) receipt {
	var r receipt
	headers := i.readLocal("/v1/models?configured=1", token, &r)
	if headers == nil {
		return receipt{}
	}
	r.Upgrade = headers.Get("Turngate-Upgrade")
	return r
}

func (r receipt) matches(p accounts.Profile) bool {
	if r.Revision == nil || *r.Revision != p.Revision || r.Reloads == 0 {
		return false
	}
	env := p.Env(os.Getenv)
	var expected, ids []string
	for _, v := range providers {
		if configured(p, v.id) {
			expected = append(expected, strings.Split(env(strings.ToUpper(v.id)+"_MODELS"), ",")...)
		}
	}
	for _, m := range r.Data {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	slices.Sort(expected)
	return slices.Equal(ids, expected)
}

func (i installation) waitReload(token string, before receipt, restoring *accounts.Profile) receipt {
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		r := i.receipt(token)
		if r.PID != 0 && r.PID != before.PID {
			return receipt{}
		}
		if r.Reloads > before.Reloads && (restoring == nil || r.matches(*restoring)) {
			return r
		}
	}
	return receipt{}
}

func (i installation) hotApply(token string, pid int, old, next accounts.Profile, notify func() error) error {
	before := i.receipt(token)
	if !before.matches(old) {
		return errors.New("无法核对运行中的账号或 Host 不支持热加载，请检查版本和 turngate logs。原服务保持不变")
	}
	// SIGUSR2 could terminate a wrapper that spawned the Host as a child.
	// Only signal a LaunchAgent running the process that answered the probe.
	if pid <= 0 || before.PID != pid {
		return errors.New("LaunchAgent 与 Host 进程不一致，请检查启动器是否用 exec 启动新版 Host。原服务保持不变")
	}
	if err := accounts.Write(i.Label, accounts.Active, next); err != nil {
		return errors.Join(err, accounts.Write(i.Label, accounts.Active, old))
	}
	var after receipt
	if notify() == nil {
		after = i.waitReload(token, before, nil)
		if after.matches(next) {
			return nil
		}
	}
	if err := accounts.Write(i.Label, accounts.Active, old); err != nil {
		return fmt.Errorf("热加载失败，未能还原钥匙串：%w", err)
	}
	if !after.matches(old) {
		// A lost signal acknowledgment or a timed-out reload can still
		// publish the new profile. Wait through that attempt for rollback.
		before.Reloads = max(before.Reloads, i.receipt(token).Reloads)
		if notify() != nil || !i.waitReload(token, before, &old).matches(old) {
			return errors.New("已还原钥匙串，尚未确认 Host 恢复，请检查 turngate logs")
		}
	}
	return errors.New("热加载失败，已保留原服务。新账号仍在待启用配置中")
}

func (i installation) verification() (string, func(*error), error) {
	// Finish the switch or restore the previous profile even if the SSH
	// terminal goes away. Never leave a permanent maintenance credential.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	dir := devicekey.Dir(filepath.Join(i.dir, "devices"))
	token, id, err := dir.Pair("Local Host verification", true)
	if err != nil {
		signal.Stop(sig)
		return "", nil, err
	}
	return token, func(err *error) {
		defer signal.Stop(sig)
		if dir.Revoke(id) != nil {
			*err = errors.Join(*err, fmt.Errorf("请手动吊销临时检查记录 %s", id))
		}
	}, nil
}

func (i installation) activate(old, next accounts.Profile) (err error) {
	if err := i.verifyFiles(); err != nil {
		return err
	}
	initial := i.pid()
	if initial == 0 {
		return errors.New("Host LaunchAgent 未运行，账号仍暂存于钥匙串")
	}
	token, finish, err := i.verification()
	if err != nil {
		return err
	}
	defer finish(&err)
	var revision [16]byte
	rand.Read(revision[:])
	next.Revision = hex.EncodeToString(revision[:])
	if old != (accounts.Profile{}) {
		return i.hotApply(token, initial, old, next, func() error {
			if i.pid() != initial {
				return errors.New("Host 进程已更换")
			}
			_, err := i.launch("kill", "SIGUSR2")
			return err
		})
	}
	// A legacy trial launcher has no managed Host to signal. Only this
	// one-time migration needs a new process and a clean on-disk ledger.
	socket, statErr := os.Lstat(filepath.Join(i.dir, "session.sock"))
	waiting := statErr == nil && socket.Mode()&os.ModeSocket != 0
	var usage struct{ Unsaved *bool }
	if !waiting && (i.readLocal("/v1/usage", token, &usage) == nil || usage.Unsaved == nil || *usage.Unsaved) {
		return errors.New("无法确认用量已落盘，保留原服务。请检查 turngate logs")
	}
	if err := accounts.Write(i.Label, accounts.Active, next); err != nil {
		return errors.Join(err, accounts.Write(i.Label, accounts.Active, old))
	}
	_, stopErr := i.launch("kill", "SIGTERM")
	if stopErr == nil {
		for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			if pid := i.pid(); pid != 0 && pid != initial && i.receipt(token).matches(next) {
				return nil
			}
		}
	}
	if err := accounts.Write(i.Label, accounts.Active, old); err != nil {
		return fmt.Errorf("切换失败，未能还原钥匙串：%w", err)
	}
	if stopErr != nil {
		return errors.New("无法重启 Host，已还原钥匙串")
	}
	pid := i.pid()
	if pid != 0 {
		if _, err := i.launch("kill", "SIGTERM"); err != nil {
			return errors.New("已还原钥匙串，无法确认运行中的 Host 配置，请检查服务")
		}
	}
	return errors.New("切换失败，已还原试用配置，请通过原试用入口重新绑定")
}
