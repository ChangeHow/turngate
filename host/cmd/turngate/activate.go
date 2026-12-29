package main

import (
	"crypto/sha256"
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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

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

func (i installation) pid() string {
	out, err := i.launch("print")
	if match := agentPID.FindSubmatch(out); err == nil && match != nil {
		return string(match[1])
	}
	return ""
}

func (i installation) readLocal(path, token string, dst any) bool {
	client := http.Client{
		Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(i.Port)+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(dst) == nil
}

func (i installation) ready(previous, token string, p accounts.Profile) bool {
	env := p.Env(os.Getenv)
	var expected []string
	for _, v := range providers {
		if configured(p, v.id) {
			expected = append(expected, strings.Split(env(strings.ToUpper(v.id)+"_MODELS"), ",")...)
		}
	}
	slices.Sort(expected)
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if pid := i.pid(); pid == "" || pid == previous {
			continue
		}
		var models struct{ Data []struct{ ID string } }
		if i.readLocal("/v1/models", token, &models) {
			var ids []string
			for _, m := range models.Data {
				ids = append(ids, m.ID)
			}
			slices.Sort(ids)
			return slices.Equal(ids, expected)
		}
	}
	return false
}

func (i installation) activate(old, next accounts.Profile) (err error) {
	if err := i.verifyFiles(); err != nil {
		return err
	}
	initial := i.pid()
	if initial == "" {
		return errors.New("Host LaunchAgent 未运行，账号仍暂存于钥匙串")
	}
	// Finish the switch or restore the previous profile even if the SSH
	// terminal goes away. Never leave a permanent maintenance credential.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(sig)
	dir := devicekey.Dir(filepath.Join(i.dir, "devices"))
	token, id, err := dir.Pair("Local account verification", true)
	if err != nil {
		return err
	}
	defer func() {
		if dir.Revoke(id) != nil {
			err = errors.Join(err, fmt.Errorf("请手动吊销临时检查记录 %s", id))
		}
	}()
	// The migration launcher can be waiting for the original trial binding
	// without a live HTTP server. An active Host must have a clean ledger.
	socket, statErr := os.Lstat(filepath.Join(i.dir, "session.sock"))
	waiting := old == (accounts.Profile{}) && statErr == nil && socket.Mode()&os.ModeSocket != 0
	var usage struct{ Unsaved *bool }
	if !waiting && (!i.readLocal("/v1/usage", token, &usage) || usage.Unsaved == nil || *usage.Unsaved) {
		return errors.New("无法确认用量已落盘，保留原服务。请检查 turngate logs")
	}
	if err := accounts.Write(i.Label, accounts.Active, next); err != nil {
		return errors.Join(err, accounts.Write(i.Label, accounts.Active, old))
	}
	_, stopErr := i.launch("kill", "SIGTERM")
	if stopErr == nil && i.ready(initial, token, next) {
		return nil
	}
	if err := accounts.Write(i.Label, accounts.Active, old); err != nil {
		return fmt.Errorf("切换失败，未能还原钥匙串：%w", err)
	}
	if stopErr != nil {
		return errors.New("无法重启 Host，已还原钥匙串")
	}
	pid := i.pid()
	if pid != "" {
		if _, err := i.launch("kill", "SIGTERM"); err != nil {
			return errors.New("已还原钥匙串，无法确认运行中的 Host 配置，请检查服务")
		}
	}
	if old == (accounts.Profile{}) {
		return errors.New("切换失败，已还原试用配置，请通过原试用入口重新绑定")
	}
	if !i.ready(pid, token, old) {
		return errors.New("已还原钥匙串，尚未确认 Host 恢复，请检查 turngate logs")
	}
	return errors.New("切换失败，已恢复原服务。新账号仍在待启用配置中")
}
