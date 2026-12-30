package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func upgradeCommand(i installation) *cobra.Command {
	return &cobra.Command{
		Use: "upgrade <turngate-host>", Short: "平滑升级已安装的 Host 请求处理程序", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := i.requireAgent(); err != nil {
				return err
			}
			backup, err := i.upgrade(args[0], i.pid, func() error {
				fmt.Fprintln(cmd.ErrOrStderr(), "正在验证候选程序，等待在途请求结束，最多等待 16 分钟…")
				_, err := i.launch("kill", "SIGUSR1")
				return err
			})
			if backup != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "原程序和设置备份：", backup)
			}
			if err == nil {
				fmt.Fprintln(cmd.OutOrStdout(), "Host 已切换，安装文件和校验值已更新。")
			}
			return err
		},
	}
}

func (i installation) upgrade(src string, pid func() int, notify func() error) (backup string, err error) {
	lock, err := i.lockSettings()
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := i.verifyFiles(); err != nil {
		return "", err
	}
	token, finish, err := i.verification()
	if err != nil {
		return "", err
	}
	defer finish(&err)
	before := i.receipt(token)
	fields := strings.Fields(before.Upgrade)
	if before.PID <= 0 || before.PID != pid() || before.Revision == nil || len(fields) != 3 || fields[0] != "worker-v1" {
		return "", errors.New("无法确认 LaunchAgent 支持平滑升级，未发送信号。首次启用须受控重启一次")
	}
	n, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return "", errors.New("无法核对 Host 升级回执")
	}
	return i.replaceHost(src, func(hash string) error {
		if pid() != before.PID || notify() != nil {
			return errors.New("无法确认升级通知送达，安装文件未更换，请检查 turngate logs")
		}
		expected := fmt.Sprintf("worker-v1 %d ", n+1)
		for deadline := time.Now().Add(17 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			r := i.receipt(token)
			if r.PID == 0 {
				continue
			}
			if r.PID != before.PID {
				break
			}
			if r.Upgrade == before.Upgrade {
				continue
			}
			if r.Upgrade == expected+"rejected" {
				return errors.New("Host 拒绝升级，保留原服务。请检查模型目录、用量落盘和候选程序")
			}
			if r.Upgrade == expected+hash && pid() == before.PID {
				return nil
			}
			break
		}
		return errors.New("未确认指定版本接管，安装文件未更换，请检查 turngate logs")
	})
}

// Only the local installer changes the executable and manifest. Stage both
// and retain the matching originals before the running Host sees a candidate.
func (i installation) replaceHost(src string, apply func(string) error) (string, error) {
	const name = "bin/turngate-host"
	target := filepath.Join(i.dir, name)
	settings := filepath.Join(i.dir, "settings.json")
	for _, path := range []string{i.dir, filepath.Dir(target)} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return "", errors.New("Host 安装目录和 bin 目录须为私有目录")
		}
	}
	if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() || info.Mode()&0100 == 0 || info.Mode()&0022 != 0 {
		return "", errors.New("请提供可信的可执行文件，且其他用户不可写入")
	}
	binary, err := os.ReadFile(src)
	if err != nil {
		return "", errors.New("无法读取候选程序")
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(binary))
	raw, err := os.ReadFile(settings)
	var config map[string]json.RawMessage
	var checksums map[string]string
	if err != nil || json.Unmarshal(raw, &config) != nil || json.Unmarshal(config["checksums"], &checksums) != nil ||
		!maps.Equal(checksums, i.Checksums) {
		return "", errors.New("Host 设置已改变，请重新核对安装")
	}
	checksums[name] = hash
	config["checksums"], _ = json.Marshal(checksums)
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", errors.New("无法准备新版安装校验值")
	}
	dir, err := os.MkdirTemp(i.dir, "upgrade.")
	if err != nil {
		return "", errors.New("无法创建升级备份目录")
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	old := filepath.Join(dir, "turngate-host")
	staged := filepath.Join(dir, "candidate")
	manifest := filepath.Join(dir, "settings.new")
	next := target + ".next"
	if os.Link(target, old) != nil || os.Link(settings, filepath.Join(dir, "settings.json")) != nil ||
		writeStaged(staged, binary, 0700) != nil || writeStaged(manifest, append(data, '\n'), 0600) != nil {
		return "", errors.New("无法备份或暂存 Host，请检查权限和磁盘")
	}
	candidate, err := os.Stat(staged)
	if err != nil || os.Link(staged, next) != nil {
		return "", errors.New("无法发布候选程序，请检查权限和已有的 .next 文件")
	}
	defer func() {
		if info, err := os.Lstat(next); err == nil && os.SameFile(info, candidate) {
			os.Remove(next)
		}
	}()
	if err := apply(hash); err != nil {
		return "", err
	}
	keep = true
	// An installer may have been waiting for a long stream. Recheck before
	// replacing either path; never install a different file than the ACK.
	check, err := os.ReadFile(staged)
	current, readErr := os.ReadFile(settings)
	if err != nil || readErr != nil || !bytes.Equal(check, binary) || !bytes.Equal(current, raw) ||
		i.verifyFiles() != nil || os.Rename(staged, target) != nil {
		return dir, errors.New("运行中的 Host 已切换，但未更新安装文件，请核对备份和下次启动版本")
	}
	if os.Rename(manifest, settings) != nil {
		rollback := filepath.Join(dir, "rollback")
		if os.Link(old, rollback) != nil || os.Rename(rollback, target) != nil {
			return dir, errors.New("安装校验值写入和程序回退均失败，请在重启前从备份恢复程序和设置")
		}
		return dir, errors.New("运行中的 Host 已切换，安装校验值更新失败，下次启动仍使用原程序")
	}
	i.Checksums = checksums
	if i.verifyFiles() != nil {
		return dir, errors.New("运行中的 Host 已切换，无法确认安装校验，请在重启前核对备份")
	}
	return dir, nil
}

func writeStaged(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}
