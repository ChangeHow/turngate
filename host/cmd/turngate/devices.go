package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"text/tabwriter"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

func devicesCommand(i installation) *cobra.Command {
	dir := i.devices()
	group := &cobra.Command{
		Use: "devices", Short: "管理设备和配对密钥",
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if os.Getenv("GATEWAY_KEYS") != "" {
				return errors.New("请使用 GATEWAY_KEY_DIR，避免与静态 GATEWAY_KEYS 混用")
			}
			return nil
		},
	}
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "列出设备、ID 和签发时间", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			devices, err := dir.List()
			if err != nil {
				return err
			}
			if len(devices) == 0 {
				cmd.Println("还没有已配对的设备。运行 turngate devices add 添加。")
				return nil
			}
			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
			fmt.Fprintln(out, "ID\t签发时间\t设备")
			for _, d := range devices {
				fmt.Fprintf(out, "%s\t%s\t%s\n", d.ID(), d.CreatedAt.Local().Format("2006-01-02 15:04"), d.Label)
			}
			return out.Flush()
		},
	}
	var local bool
	add := &cobra.Command{
		Use: "add [名称]", Short: "签发一把新设备密钥", Args: cobra.MaximumNArgs(1),
		PreRunE: func(*cobra.Command, []string) error { return interactive() },
		RunE: func(cmd *cobra.Command, args []string) error {
			var label string
			if len(args) == 1 {
				label = args[0]
			} else if err := huh.NewInput().Title("设备名称").Placeholder("Work MBP").
				Value(&label).Validate(devicekey.ValidateLabel).Run(); err != nil {
				return err
			}
			if err := devicekey.ValidateLabel(label); err != nil {
				return err
			}
			if i.Label != "" && os.Getenv("GATEWAY_KEY_DIR") == "" {
				if err := i.verifyFiles(); err != nil {
					return err
				}
			}
			copyKey := false
			if runtime.GOOS == "darwin" {
				copyKey = os.Getenv("SSH_CONNECTION") == ""
				if err := huh.NewSelect[bool]().Title("如何领取 "+label+" 的 Key？").
					Description("Key 仅交付一次。遗失后需要吊销并重新签发。").
					Options(huh.NewOption("复制到 Host 剪贴板", true), huh.NewOption("在此终端显示", false)).
					Value(&copyKey).Run(); err != nil {
					return err
				}
			}
			key, id, err := dir.Pair(label, local)
			if err != nil {
				return err
			}
			domain := i.Domain
			if local {
				domain = "local"
			}
			fmt.Fprintf(os.Stderr, "%s · %s\n", label, id)
			if domain != "" {
				fmt.Fprintln(os.Stderr, "Gateway domain:", domain)
			}
			if copyKey {
				copy := exec.Command("/usr/bin/pbcopy")
				copy.Stdin = strings.NewReader(key)
				err = copy.Run()
				if err == nil {
					fmt.Fprintln(os.Stderr, "API Key 已复制到 Host 剪贴板，粘贴后请清空。")
				}
			} else {
				_, err = fmt.Fprintln(os.Stderr, "API Key（只显示一次）\n"+key)
			}
			if err != nil {
				if dir.Revoke(id) != nil {
					return fmt.Errorf("交付失败，请检查并手动吊销设备 %s", id)
				}
				return errors.New("交付失败，已撤销本次签发")
			}
			return nil
		},
	}
	add.Flags().BoolVar(&local, "local", false, "签发同机 Key，Gateway domain 填 local")
	remove := &cobra.Command{
		Use: "remove [ID 或名称]", Aliases: []string{"rm"}, Short: "确认后立即吊销设备密钥", Args: cobra.MaximumNArgs(1),
		PreRunE: func(*cobra.Command, []string) error { return interactive() },
		RunE: func(cmd *cobra.Command, args []string) error {
			devices, err := dir.List()
			if err != nil {
				return err
			}
			if len(devices) == 0 {
				return errors.New("没有可吊销的设备")
			}
			var options []huh.Option[string]
			for _, d := range devices {
				if len(args) == 0 || d.ID() == args[0] || d.Label == args[0] {
					text := fmt.Sprintf("%s · %s · %s", d.Label, d.ID(), d.CreatedAt.Local().Format("2006-01-02 15:04"))
					options = append(options, huh.NewOption(text, d.ID()))
				}
			}
			if len(options) == 0 {
				return errors.New("未找到该设备，请运行 turngate devices list")
			}
			id := options[0].Value
			if len(args) == 0 || len(options) > 1 {
				if err := huh.NewSelect[string]().Title("选择要吊销的设备").Options(options...).Value(&id).Run(); err != nil {
					return err
				}
			}
			for _, option := range options {
				if option.Value != id {
					continue
				}
				var confirmed bool
				if err := huh.NewConfirm().Title("吊销 " + option.Key + "？").Description("下一次请求起失效，无法恢复。").
					Affirmative("吊销").Negative("取消").Value(&confirmed).Run(); err != nil {
					return err
				}
				if !confirmed {
					return huh.ErrUserAborted
				}
				if err := dir.Revoke(id); err != nil {
					return err
				}
				cmd.Println("已吊销", option.Key)
				return nil
			}
			return errors.New("未选择设备")
		},
	}
	group.AddCommand(list, add, remove)
	return group
}
