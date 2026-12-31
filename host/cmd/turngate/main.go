// Command turngate manages the local Host. It never opens a management port.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"charm.land/huh/v2"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
	"github.com/ChangeHow/turngate/host/internal/gateway"
)

type installation struct {
	dir       string
	Label     string            `json:"label"`
	Domain    string            `json:"domain"`
	Control   string            `json:"control"`
	Port      int               `json:"local_port"`
	Checksums map[string]string `json:"checksums"`
}

func (i installation) devices() devicekey.Dir {
	return devicekey.Dir(cmp.Or(os.Getenv("GATEWAY_KEY_DIR"), filepath.Join(i.dir, "devices")))
}

func interactive() error {
	if !term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stderr.Fd()) {
		return errors.New("请在 Host 的交互式终端运行，使用 SSH 时请加 -t")
	}
	return nil
}

func command(i installation) *cobra.Command {
	root := &cobra.Command{
		Use: "turngate", Short: "在本机管理 Turngate Host",
		SilenceUsage: true, SilenceErrors: true,
		Example:           "  turngate auth login\n  turngate devices add \"Work MBP\"\n  turngate devices list\n  turngate devices rm",
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.SetOut(os.Stdout)
	root.SetErr(os.Stderr)
	var report gateway.UsageOptions
	usage := &cobra.Command{
		Use: "usage", Short: "查看厂商、订阅、模型和速度档位的用量", Args: cobra.NoArgs,
		Example: "  turngate usage --by provider\n  turngate usage --by tool\n  turngate usage --plan prolite --quota-week --by model\n  turngate usage --provider codex --model gpt-6.1-terra --last 30m",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := cmp.Or(os.Getenv("USAGE_FILE"), filepath.Join(i.dir, "usage.json"))
			if cmd.Flags().Changed("last") && report.Last <= 0 {
				return errors.New("--last 必须大于零")
			}
			return report.Print(path, cmd.OutOrStdout())
		},
	}
	usage.Flags().StringVar(&report.By, "by", "", "按 provider、model、tier 汇总用量，或用 tool 查看模型发起的工具调用")
	usage.Flags().StringVar(&report.Provider, "provider", "", "筛选 codex、openai-api、glm-coding、glm-api、deepseek，或厂商 gpt、glm")
	usage.Flags().StringVar(&report.Plan, "plan", "", "按 Codex 套餐标识筛选：prolite（Pro 100）、pro（Pro 200）、promax（Pro 500）、unknown 等")
	usage.Flags().StringVar(&report.Model, "model", "", "筛选基础模型 ID")
	usage.Flags().StringVar(&report.Tier, "tier", "", "筛选请求档位：standard、fast、ultrafast、other")
	usage.Flags().DurationVar(&report.Last, "last", 0, "最近的完整分钟，例如 30m、24h")
	usage.Flags().BoolVar(&report.QuotaWeek, "quota-week", false, "按最近一次厂商额度快照查询当前 Codex 周窗口内的完整分钟")
	var lines int
	var follow bool
	logs := &cobra.Command{
		Use: "logs", Short: "查看 Host 连接状态和聚合诊断日志", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := cmp.Or(os.Getenv("GATEWAY_LOG_DIR"), filepath.Join(i.dir, "diagnostics"))
			path := filepath.Join(dir, "host.log")
			info, err := os.Lstat(path)
			if !filepath.IsAbs(dir) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
				return errors.New("找不到可读取的私有 Host 日志")
			}
			if lines < 1 {
				return errors.New("行数须大于零")
			}
			args := []string{"-n", strconv.Itoa(lines)}
			if follow {
				args = append(args, "-F")
			}
			tail := exec.Command("tail", append(args, path)...)
			tail.Stdout = cmd.OutOrStdout()
			return tail.Run()
		},
	}
	logs.Flags().IntVarP(&lines, "lines", "n", 30, "显示最近的行数")
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "持续显示新日志")
	root.AddCommand(devicesCommand(i), authCommand(i), upgradeCommand(i), usage, logs)
	return root
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	i := installation{dir: filepath.Join(home, "Library", "Application Support", "Turngate")}
	settings := filepath.Join(i.dir, "settings.json")
	info, err := os.Lstat(settings)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("Host settings.json 必须是私有文件")
		}
		data, err := os.ReadFile(settings)
		if err != nil {
			return errors.New("无法读取 Host 设置")
		}
		if json.Unmarshal(data, &i) != nil {
			return errors.New("Host settings.json 无法解析")
		}
	} else if !os.IsNotExist(err) {
		return errors.New("无法读取 Host 设置")
	}
	return command(i).Execute()
}

func main() {
	if err := run(); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			fmt.Fprintln(os.Stderr, "已取消。")
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "Turngate:", err)
		os.Exit(1)
	}
}
