package cmd

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"

	mcpserver "cworker/pkg/mcp"
	"cworker/pkg/protocol"
	"github.com/kardianos/service"
	"github.com/spf13/cobra"
)

var (
	mcpDataDir       string
	mcpPublicURL     string
	mcpBindAddr      string
	mcpServeBindAddr string
	mcpRestart       bool
)

var mcpClientRedirectURIs []string

func resolveMCPDataDir() string {
	if mcpDataDir != "" {
		return mcpDataDir
	}
	return protocol.DefaultDataDir()
}

func isCworkerServiceRunning() bool {
	s, _, err := newCworkerService()
	if err != nil {
		return false
	}
	st, err := s.Status()
	return err == nil && st == service.StatusRunning
}

func restartServiceIfRunning(autoRestart bool, out io.Writer) {
	s, _, err := newCworkerService()
	if err != nil {
		return
	}
	st, err := s.Status()
	if err != nil || st != service.StatusRunning {
		return
	}
	if !autoRestart {
		fmt.Fprintln(out, "[INFO] Detected running 'cworker' service. Run 'cw service restart' to apply port/switch changes.")
		return
	}
	if err := s.Restart(); err != nil {
		fmt.Fprintf(out, "[WARN] Failed to restart 'cworker' service automatically: %v (run 'cw service restart' manually)\n", err)
		return
	}
	fmt.Fprintln(out, "[OK] 'cworker' service restarted.")
}

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "管理内建远端 MCP 服务器与 OAuth 2.1 客户端凭证",
}

var mcpEnableCmd = &cobra.Command{
	Use:   "enable",
	Short: "开启当前节点的远端 MCP 服务 (写入 ~/.cworker/mcp.json)",
	RunE: func(cmd *cobra.Command, args []string) error {
		store := mcpserver.NewConfigStore(resolveMCPDataDir())
		cfg, err := store.Enable(mcpPublicURL, mcpBindAddr)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "[OK] MCP enabled.\n")
		fmt.Fprintf(out, "  Config:     %s\n", store.Path())
		fmt.Fprintf(out, "  Bind:       %s\n", cfg.Bind)
		fmt.Fprintf(out, "  Public URL: %s\n", cfg.PublicURL)
		fmt.Fprintf(out, "  Endpoint:   %s/mcp\n", cfg.PublicURL)
		if len(cfg.Clients) == 0 {
			fmt.Fprintln(out, "[INFO] No OAuth clients yet. Create one with: cw mcp client add gemini")
		}
		restartServiceIfRunning(mcpRestart, out)
		return nil
	},
}

var mcpDisableCmd = &cobra.Command{
	Use:   "disable",
	Short: "关闭当前节点的远端 MCP 服务 (保留已有客户端配置)",
	RunE: func(cmd *cobra.Command, args []string) error {
		store := mcpserver.NewConfigStore(resolveMCPDataDir())
		if _, err := store.Disable(); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "[OK] MCP disabled (%s).\n", store.Path())
		restartServiceIfRunning(mcpRestart, out)
		return nil
	},
}

var mcpStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "查看当前节点的 MCP 配置与状态",
	RunE: func(cmd *cobra.Command, args []string) error {
		store := mcpserver.NewConfigStore(resolveMCPDataDir())
		cfg, err := store.Load()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		state := "DISABLED"
		if cfg.Enabled {
			state = "ENABLED"
		}
		fmt.Fprintf(out, "MCP Status: %s\n", state)
		fmt.Fprintf(out, "Config:     %s\n", store.Path())
		fmt.Fprintf(out, "Bind:       %s\n", cfg.Bind)
		if cfg.PublicURL != "" {
			fmt.Fprintf(out, "Public URL: %s\n", cfg.PublicURL)
			fmt.Fprintf(out, "Endpoint:   %s/mcp\n", cfg.PublicURL)
		}
		fmt.Fprintf(out, "Clients:    %d\n", len(cfg.Clients))
		return nil
	},
}

var mcpServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "前台启动 MCP 服务器 (读取 ~/.cworker/mcp.json，适合临时调试)",
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir := resolveMCPDataDir()
		store := mcpserver.NewConfigStore(dataDir)
		cfg, err := store.Load()
		if err != nil {
			return err
		}
		if cfg.PublicURL == "" {
			return fmt.Errorf("public_url not configured; run 'cw mcp enable --public-url https://your-domain' first")
		}
		if _, err := mcpserver.ValidatePublicURL(cfg.PublicURL); err != nil {
			return err
		}
		bind := cfg.Bind
		if mcpServeBindAddr != "" {
			bind = mcpServeBindAddr
		}
		if cfg.Enabled && isCworkerServiceRunning() && bind == cfg.Bind {
			fmt.Fprintln(cmd.OutOrStdout(), "[WARN] Detected running 'cworker' service with MCP enabled. It may already own "+bind+" (use --bind to debug on another port, or check 'cw service status').")
		}
		srv, err := mcpserver.NewServer(mcpserver.ServerOptions{
			DataDir: dataDir,
			Bind:    bind,
		})
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(cmdContext(cmd), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		fmt.Fprintf(cmd.OutOrStdout(), "[cworker-mcp] Serving on %s (public: %s/mcp)\n", bind, cfg.PublicURL)
		return srv.Start(ctx)
	},
}

var mcpClientCmd = &cobra.Command{
	Use:   "client",
	Short: "管理允许连接 MCP 的 OAuth 2.1 客户端凭证 (增删改即时生效，无需重启服务)",
}

var mcpClientAddCmd = &cobra.Command{
	Use:   "add <label>",
	Short: "生成新的 OAuth client_id 与 client_secret (密钥仅本次明文打印)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store := mcpserver.NewConfigStore(resolveMCPDataDir())
		gen, err := store.AddClient(args[0], mcpClientRedirectURIs...)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "[OK] OAuth client '%s' created (effective immediately, no restart needed).\n", gen.Label)
		fmt.Fprintf(out, "  Client ID:     %s\n", gen.ClientID)
		fmt.Fprintf(out, "  Client Secret: %s\n", gen.ClientSecret)
		fmt.Fprintln(out, "  (Store the secret now — only its SHA-256 hash is saved on disk.)")
		return nil
	},
}

var mcpClientListCmd = &cobra.Command{
	Use:   "list",
	Short: "列出已登记的 OAuth 客户端 (不显示密钥)",
	RunE: func(cmd *cobra.Command, args []string) error {
		store := mcpserver.NewConfigStore(resolveMCPDataDir())
		views, err := store.ListClients()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if len(views) == 0 {
			fmt.Fprintln(out, "No MCP OAuth clients registered.")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "LABEL\tCLIENT ID\tCREATED AT")
		for _, v := range views {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", v.Label, v.ClientID, v.CreatedAt.Local().Format("2006-01-02 15:04:05"))
		}
		return tw.Flush()
	},
}

var mcpClientRemoveCmd = &cobra.Command{
	Use:   "remove <label-or-client-id>",
	Short: "移除 OAuth 客户端并立即吊销其所有 Token",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir := resolveMCPDataDir()
		store := mcpserver.NewConfigStore(dataDir)
		removedID, removedLabel, err := store.RemoveClient(args[0])
		if err != nil {
			return err
		}
		tokenStore := mcpserver.NewTokenStore(dataDir)
		if err := tokenStore.RevokeClientTokens(removedID); err != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "[WARN] Client removed, but failed to purge token ledger: %v\n", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "[OK] OAuth client '%s' (%s) removed and its tokens revoked.\n", removedLabel, removedID)
		return nil
	},
}

func init() {
	mcpCmd.PersistentFlags().StringVar(&mcpDataDir, "data-dir", "", "数据目录 (默认为 ~/.cworker)")

	mcpEnableCmd.Flags().StringVar(&mcpPublicURL, "public-url", "", "公网 HTTPS Origin (例如 https://mcp.example.com)")
	mcpEnableCmd.Flags().StringVar(&mcpBindAddr, "bind", mcpserver.DefaultBindAddr, "本地监听地址 (host:port)")
	mcpEnableCmd.Flags().BoolVar(&mcpRestart, "restart", false, "若本机 cworker 服务正在运行，自动重启使端口配置生效")
	_ = mcpEnableCmd.MarkFlagRequired("public-url")

	mcpDisableCmd.Flags().BoolVar(&mcpRestart, "restart", false, "若本机 cworker 服务正在运行，自动重启使关闭立即生效")

	mcpServeCmd.Flags().StringVar(&mcpServeBindAddr, "bind", "", "覆盖配置文件中的监听地址 (host:port)")

	mcpClientAddCmd.Flags().StringArrayVar(&mcpClientRedirectURIs, "redirect-uri", nil, "可选：绑定精确匹配的 OAuth redirect_uri 白名单（可多次指定，防 Open Redirect）")

	mcpClientCmd.AddCommand(mcpClientAddCmd)
	mcpClientCmd.AddCommand(mcpClientListCmd)
	mcpClientCmd.AddCommand(mcpClientRemoveCmd)

	mcpCmd.AddCommand(mcpEnableCmd)
	mcpCmd.AddCommand(mcpDisableCmd)
	mcpCmd.AddCommand(mcpStatusCmd)
	mcpCmd.AddCommand(mcpServeCmd)
	mcpCmd.AddCommand(mcpClientCmd)
	RootCmd.AddCommand(mcpCmd)
}
