package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/gateway"
)

var providers = []struct{ id, name string }{
	{"glm", "智谱 GLM · 国内 Coding Plan"},
	{"deepseek", "DeepSeek · 按量 API"},
	{"gpt", "OpenAI · GPT"},
}

func configured(p accounts.Profile, vendor string) bool {
	switch vendor {
	case "glm":
		return p.GLM != ""
	case "deepseek":
		return p.DeepSeek != ""
	default:
		return p.OpenAI != "" || p.Codex != "" || p.Legacy != ""
	}
}

func inventory(p accounts.Profile) string {
	var names []string
	for _, v := range providers {
		if configured(p, v.id) {
			name := v.name
			if v.id == "gpt" {
				if p.Legacy != "" {
					name += " (Codex Legacy)"
				} else if p.Codex != "" {
					name += " (Codex · 手动令牌)"
				} else {
					name += " (API)"
				}
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, "、")
}

func authCommand(i installation) *cobra.Command {
	auth := &cobra.Command{
		Use: "auth", Short: "管理本机厂商账号",
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if runtime.GOOS != "darwin" || !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*turngate[a-zA-Z0-9.-]*$`).MatchString(i.Label) ||
				i.Port < 1 || i.Port > 65535 {
				return errors.New("账号管理需要本机已安装的 Turngate macOS LaunchAgent")
			}
			return nil
		},
	}
	var headless bool
	login := &cobra.Command{
		Use: "login [glm|deepseek|gpt]", Short: "选择厂商，添加或更新一个账号", Args: cobra.MaximumNArgs(1),
		Example: "  turngate auth login\n  turngate auth login gpt\n  turngate auth login gpt --headless",
		RunE: func(_ *cobra.Command, args []string) error {
			var opts loginOptions
			if len(args) > 0 {
				opts.vendor = strings.ToLower(args[0])
				if opts.vendor == "openai" {
					opts.vendor = "gpt"
				}
			}
			if headless {
				if opts.vendor != "" && opts.vendor != "gpt" {
					return errors.New("--headless 仅适用于 GPT 的 Codex Legacy 设备码登录")
				}
				opts.vendor, opts.headless = "gpt", true
			}
			return i.changeAccounts(&opts)
		},
	}
	login.Flags().BoolVar(&headless, "headless", false, "直接用 Codex Legacy 设备码登录 GPT，无需在 Host 打开浏览器")
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "查看正式账号和待启用的配置", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if interactive() == nil {
				if err := ensureKeychain(); err != nil {
					return err
				}
			}
			active, err := accounts.Read(i.Label, accounts.Active)
			if err != nil {
				return err
			}
			pending, err := accounts.Read(i.Label, accounts.Pending)
			if err != nil {
				return err
			}
			cmd.Println("正式配置：", inventory(active))
			if pending != (accounts.Profile{}) {
				cmd.Println("待启用：", inventory(pending))
			}
			if active == (accounts.Profile{}) && pending == (accounts.Profile{}) {
				cmd.Println("运行 turngate auth login 添加厂商。临时试用账号不计入正式配置。")
			}
			return nil
		},
	}
	apply := &cobra.Command{
		Use: "apply", Short: "热加载已暂存的厂商账号", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return i.changeAccounts(nil) },
	}
	auth.AddCommand(login, list, apply)
	return auth
}

// The SSH security session can be locked even while the desktop is unlocked.
// Let macOS read its password directly from the controlling terminal.
func ensureKeychain() error {
	const security = "/usr/bin/security"
	check := func() error { return exec.Command(security, "show-keychain-info").Run() }
	err := check()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 36 { // errSecInteractionNotAllowed
		return errors.New("无法检查默认登录钥匙串，请检查 Host 钥匙串设置")
	}
	fmt.Fprintln(os.Stderr, "登录钥匙串已锁定。请在 macOS 提示中输入 Host 钥匙串密码（通常是 Mac 登录密码）。")
	unlock := exec.Command(security, "unlock-keychain")
	unlock.Stdin, unlock.Stdout, unlock.Stderr = os.Stdin, os.Stderr, os.Stderr
	if unlock.Run() != nil || check() != nil {
		return errors.New("钥匙串未解锁，已停止操作")
	}
	return nil
}

type loginOptions struct {
	vendor   string
	headless bool
}

func (i installation) login(p *accounts.Profile, opts loginOptions, grant *accounts.LegacyLogin) error {
	id := opts.vendor
	if id == "" {
		var options []huh.Option[string]
		for _, provider := range providers {
			name := provider.name
			if configured(*p, provider.id) {
				name += "  ·  更新凭据"
			}
			options = append(options, huh.NewOption(name, provider.id))
		}
		if err := huh.NewSelect[string]().Title("选择厂商").Options(options...).Value(&id).Run(); err != nil {
			return err
		}
	}
	title := ""
	var target *string
	switch id {
	case "glm":
		title, target = "智谱 GLM Coding Plan · API Key", &p.GLM
	case "deepseek":
		title, target = "DeepSeek · API Key", &p.DeepSeek
	case "gpt":
		method := "legacy"
		if !opts.headless {
			if err := huh.NewSelect[string]().Title("GPT 登录方式").
				Options(huh.NewOption("Codex Legacy · 设备码登录（订阅额度）", "legacy"),
					huh.NewOption("OpenAI API Key · 按量计费", "api")).Value(&method).Run(); err != nil {
				return err
			}
		}
		if method == "legacy" {
			if p.OpenAI != "" {
				p.GPTModels = ""
			}
			return i.loginLegacy(p, grant)
		}
		if p.OpenAI == "" {
			p.GPTModels = ""
		}
		p.OpenAI, p.Codex, p.Legacy, p.AccountID = "", "", "", ""
		if err := promptModels(p); err != nil {
			return err
		}
		title, target = "OpenAI · API Key", &p.OpenAI
	default:
		return errors.New("请选择 glm、deepseek 或 gpt")
	}
	// Never put a previously stored credential into an editable prompt.
	var value string
	if err := huh.NewInput().Title(title).Description("仅写入本机登录钥匙串。验证时只读取额度或模型列表。").
		EchoMode(huh.EchoModePassword).Value(&value).Validate(accounts.ValidateSecret).Run(); err != nil {
		return err
	}
	*target = value
	if err := p.Validate(); err != nil {
		return err
	}
	if err := p.CheckLegacy(i.Label); err != nil {
		return err
	}
	if i.Control != "" {
		if err := p.CheckRegistration(i.Label); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "正在验证账号…")
	return gateway.VerifyLogin(id, p.Env(os.Getenv))
}

func promptModels(p *accounts.Profile) error {
	return huh.NewInput().Title("GPT 模型 ID").Description("填写账号可用的模型，多个用英文逗号分隔。").
		Value(&p.GPTModels).Validate(accounts.ValidateModels).Run()
}

func (i installation) loginLegacy(p *accounts.Profile, grant *accounts.LegacyLogin) error {
	login, err := accounts.LoginLegacy(context.Background(), func(url, code string) {
		fmt.Fprintf(os.Stderr, "\n在手机或另一台电脑上打开 %s\n输入一次性设备码：%s\n请勿分享此码。等待授权，最多 15 分钟（Ctrl+C 取消）…\n", url, code)
	})
	if err != nil {
		return err
	}
	if err := p.SelectLegacy(login); err != nil {
		return err
	}
	if i.Control != "" {
		if err := p.CheckRegistration(i.Label, login.Access, login.Refresh); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "正在核验 Codex 订阅额度…")
	env := accounts.Profile{Codex: login.Access, AccountID: login.AccountID}.Env(os.Getenv)
	if err := gateway.VerifyLogin("gpt", env); err != nil {
		return err
	}
	if models := gateway.CodexModels(env); models != "" {
		p.GPTModels = models
	} else {
		fmt.Fprintln(os.Stderr, "已核验订阅额度，未能自动获取模型目录。")
		if err := promptModels(p); err != nil {
			return err
		}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "已核验订阅额度。模型：", p.GPTModels)
	*grant = login
	return nil
}

func (i installation) changeAccounts(opts *loginOptions) error {
	if err := interactive(); err != nil {
		return err
	}
	// Serialize local editors through the existing private installation file.
	lock, err := os.Open(filepath.Join(i.dir, "settings.json"))
	if err != nil {
		return errors.New("无法读取 Host 设置")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("已有另一个终端在管理账号")
	}
	if err := ensureKeychain(); err != nil {
		return err
	}
	if i.Control != "" {
		if err := (accounts.Profile{}).CheckRegistration(i.Label); err != nil {
			return err
		}
	}
	active, err := accounts.Read(i.Label, accounts.Active)
	if err != nil {
		return err
	}
	pending, err := accounts.Read(i.Label, accounts.Pending)
	if err != nil {
		return err
	}
	next := pending
	applyOnly := opts == nil
	var grant accounts.LegacyLogin
	if applyOnly {
		if next == (accounts.Profile{}) {
			return errors.New("没有待启用的账号")
		}
		if err := next.CheckLegacy(i.Label); err != nil {
			return err
		}
	} else {
		if next == (accounts.Profile{}) {
			next = active
		}
		if err := i.login(&next, *opts, &grant); err != nil {
			return err
		}
	}
	warning := "新请求立即使用新配置，正在生成的请求不受影响。"
	action := "立即启用"
	if active == (accounts.Profile{}) {
		warning = "首次从试用入口迁移需要重启一次，会中断正在生成的请求。临时试用凭据不会迁移。"
		action = "迁移并启用"
	}
	apply := false
	negative := "仅保存，稍后启用"
	if applyOnly {
		negative = "取消"
	}
	if err := huh.NewConfirm().Title("启用 " + inventory(next) + "？").Description(warning).
		Affirmative(action).Negative(negative).Value(&apply).Run(); err != nil {
		return err
	}
	if !applyOnly {
		if grant.Access != "" {
			if err := next.StoreLegacy(i.Label, grant); err != nil {
				return err
			}
		}
		if err := accounts.Write(i.Label, accounts.Pending, next); err != nil {
			return errors.Join(err, next.DiscardUnused(i.Label))
		}
		if pending.Legacy != next.Legacy {
			if err := pending.DiscardUnused(i.Label); err != nil {
				return err
			}
		}
	}
	if !apply {
		if applyOnly {
			return huh.ErrUserAborted
		}
		fmt.Fprintln(os.Stderr, "已保存，运行中的 Host 保持不变。继续用 turngate auth login 添加账号，或用 turngate auth apply 启用。")
		return nil
	}
	fmt.Fprintln(os.Stderr, "正在启用厂商账号…")
	if err := i.activate(active, next); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "已启用：", inventory(next))
	if accounts.Write(i.Label, accounts.Pending, accounts.Profile{}) != nil {
		return errors.New("Host 已切换，但未能清除待启用配置，请检查登录钥匙串")
	}
	if active.Legacy != next.Legacy {
		return active.DiscardUnused(i.Label)
	}
	return nil
}
