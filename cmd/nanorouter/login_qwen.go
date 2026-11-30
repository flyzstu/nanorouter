// login qwen 子命令：执行 Qwen 设备码登录，两条线可选：
//   - oauth（默认，免费线）：chat.qwen.ai 设备码 + PKCE，凭据写入
//     ~/.nanorouter/qwen_oauth_creds.json（0600）
//   - subscription（订阅线）：auth.qwen.ai 设备码，凭据写入
//     ~/.nanorouter/qwen_subscription_credentials.json（0600）
//
// 未登录时网关候选只读回退官方 qwen CLI 的凭据文件（~/.qwen/）。

package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/nanorouter/nanorouter/internal/router"
)

// newLoginQwenCommand 组装 login qwen 子命令。
func newLoginQwenCommand() *cobra.Command {
	var (
		line      string
		authURL   string
		webURL    string
		timeout   time.Duration
		noBrowser bool
	)
	cmd := &cobra.Command{
		Use:   "qwen",
		Short: "Log in to Qwen via device authorization (free OAuth or subscription)",
		Long: `Log in to Qwen via device authorization, mirroring the qwen-code CLI.

Two lines are supported:
  --line oauth         Free OAuth line (chat.qwen.ai, PKCE). Default.
  --line subscription  Subscription line (auth.qwen.ai, paid membership).

On a machine with a browser:
  nanorouter login qwen --line subscription
  The browser opens automatically. After authorization, the credential is saved.

On a headless/remote server:
  nanorouter login qwen --line subscription --no-browser
  Copy the printed URL, open it in a browser on your local machine, and
  authorize. The command polls until you finish, then saves the credential.

Credentials are saved under ~/.nanorouter/ (0600). Without a login, qwen
candidates fall back to reading the official qwen CLI credentials (~/.qwen/)
read-only. Configure candidates with qwen_oauth: true (model coder-model) or
qwen_subscription: true (model qwen4-max / qwen3.8-max / qwen3.8-flash).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Minute)
			defer cancel()

			opts := router.QwenLoginOptions{
				Line:        line,
				AuthBaseURL: authURL,
				WebBaseURL:  webURL,
				PollTimeout: timeout,
				Output:      cmd.ErrOrStderr(),
			}
			if !noBrowser {
				opts.OpenBrowser = openBrowser
			}

			path, err := router.RunQwenLogin(ctx, opts)
			if err != nil {
				return err
			}

			fmt.Fprintf(cmd.ErrOrStderr(), "login qwen: credential file: %s\n", path)
			return nil
		},
	}

	cmd.Flags().StringVar(&line, "line", router.QwenLineOAuth, "auth line: oauth (free) or subscription")
	cmd.Flags().StringVar(&authURL, "auth-url", "", "OAuth API origin (default: https://chat.qwen.ai for oauth, https://auth.qwen.ai for subscription)")
	cmd.Flags().StringVar(&webURL, "web-url", "", "authorization page origin (default https://chat.qwen.ai)")
	cmd.Flags().DurationVar(&timeout, "timeout", router.QwenLoginTimeout, "timeout for authorization")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "do not open the browser automatically")

	return cmd
}
