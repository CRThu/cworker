package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cworker/pkg/protocol"
	"github.com/spf13/cobra"
)

var (
	runNodeName string
	runJobName  string
	runDir      string
	runToken    string
	runShell    string
	runUser     string
	runWait     bool
	runClean    bool
)

var runCmd = &cobra.Command{
	Use:   "run [flags] <command>",
	Short: "派发新任务到指定节点 (或自动负载均衡调度)",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		// 互斥门禁：-c 必须搭配 -w 使用
		if runClean && !runWait {
			return fmt.Errorf("flag '-c / --clean' requires '-w / --wait' (ephemeral clean is only permitted during synchronous execution)")
		}
		if err := validateRunUserFlag(cmd.Flags().Changed("user"), runUser); err != nil {
			return err
		}

		rawCommand := formatCommandLine(args)
		cli := newCmdClient()

		info, err := cli.RunJobWithContext(cmdContext(cmd), protocol.RunJobRequest{
			Name:              runJobName,
			Node:              runNodeName,
			Command:           rawCommand,
			Shell:             runShell,
			Dir:               runDir,
			User:              runUser,
			KillOnDisconnect:  runWait,
			CleanOnDisconnect: runClean,
		}, runToken)
		if err != nil {
			return fmt.Errorf("dispatch failed: %w", err)
		}

		// 默认异步后台执行模式 (完全保持向后兼容)
		if !runWait {
			fmt.Printf("[OK] Job %s dispatched to node '%s' (PID: %d)\n", info.ID, info.Node, info.PID)
			fmt.Printf("Use 'cw logs %s -f' to stream live logs.\n", info.ID)
			return nil
		}

		// 前台同步阻塞模式 (-w)
		sigCtx, stopSig := signal.NotifyContext(cmdContext(cmd), os.Interrupt, syscall.SIGTERM)
		defer stopSig()

		// 挂接实时流式输出 (声明当前连接为该前台同步任务的专属看门狗 Watchdog)
		streamErr := cli.StreamLogsNode(sigCtx, info.Node, info.ID, os.Stdout, runWait)

		// 响应本地信号中断：联动强杀远端 Win32 Job Object 进程树并清理现场
		if sigCtx.Err() != nil {
			fmt.Fprintln(os.Stderr, "\n[WARN] Execution interrupted, terminating remote process tree...")
			_, _ = cli.KillJobNode(info.Node, info.ID)
			if runClean {
				_, _ = cli.CleanJobWithContext(context.Background(), info.Node, info.ID)
			}
			return &ExitError{Code: 130, Msg: "interrupted by user"}
		}

		// 若日志流异常断开，输出告警提示用户
		if streamErr != nil {
			fmt.Fprintf(os.Stderr, "[WARN] Log stream disconnected: %v\n", streamErr)
		}

		// 查询任务最新状态
		finalInfo, qErr := cli.GetJobInfoWithContext(cmdContext(cmd), info.Node, info.ID)

		// 若实时日志流提前结束或异常中断，但远端任务仍在执行中 (RUNNING)，
		// 启动状态轮询收敛等待终态，严格捍卫 -w 前台同步阻塞契约，并杜绝 -c 误触发 409 活跃任务保护
		if qErr == nil && finalInfo != nil && finalInfo.Status == protocol.JobStatusRunning {
			pollTicker := time.NewTicker(200 * time.Millisecond)
			defer pollTicker.Stop()
			for finalInfo != nil && finalInfo.Status == protocol.JobStatusRunning {
				select {
				case <-sigCtx.Done():
					fmt.Fprintln(os.Stderr, "\n[WARN] Execution interrupted, terminating remote process tree...")
					_, _ = cli.KillJobNode(info.Node, info.ID)
					if runClean {
						_, _ = cli.CleanJobWithContext(context.Background(), info.Node, info.ID)
					}
					return &ExitError{Code: 130, Msg: "interrupted by user"}
				case <-pollTicker.C:
					updatedInfo, err := cli.GetJobInfoWithContext(sigCtx, info.Node, info.ID)
					if err == nil && updatedInfo != nil {
						finalInfo = updatedInfo
					}
				}
			}
		}

		// 终态 ExitCode 判定契约
		exitCode := 0
		if finalInfo != nil && finalInfo.Status != protocol.JobStatusRunning {
			exitCode = finalInfo.ExitCode
		} else if streamErr != nil {
			exitCode = 1
		}

		// 若开启了 -c，执行完自动物理销毁远端临时任务及日志 (此时任务已达终态，绝不触发 409)
		if runClean {
			_, cleanErr := cli.CleanJobWithContext(context.Background(), info.Node, info.ID)
			if cleanErr != nil && !strings.Contains(cleanErr.Error(), "400") {
				// 老版本 400 自动优雅降级，其余非预期异常仅输出警告，绝不污染用户退出码
				fmt.Fprintf(os.Stderr, "[WARN] Auto clean job failed: %v\n", cleanErr)
			}
		}

		// 退出码对齐契约
		if exitCode != 0 {
			return &ExitError{Code: exitCode}
		}
		return nil
	},
}

func init() {
	runCmd.Flags().StringVarP(&runNodeName, "node", "n", "", "目标节点名称/主机名/IP")
	runCmd.Flags().StringVar(&runJobName, "name", "", "任务自定义名称")
	runCmd.Flags().StringVar(&runDir, "dir", "", "任务执行工作路径 (CWD)")
	runCmd.Flags().StringVar(&runToken, "token", "", "远端 Worker 认证 Token (首次连接传入自动记忆)")
	runCmd.Flags().BoolVarP(&runWait, "wait", "w", false, "前台同步阻塞执行并实时流式输出日志，进程退出码严格对齐")
	runCmd.Flags().BoolVarP(&runClean, "clean", "c", false, "任务执行完毕后自动物理清理临时任务及日志 (必须搭配 -w/-wait)")
	runCmd.Flags().StringVarP(&runShell, "shell", "s", "cmd", "指定执行外壳: cmd (默认), pwsh, powershell, bash")
	runCmd.Flags().StringVar(&runUser, "user", "", "以已登录用户身份执行 (无值自动匹配唯一活跃会话；指定用户必须用 --user=<username>)")
	runCmd.Flags().Lookup("user").NoOptDefVal = protocol.ActiveUserSession
	RootCmd.AddCommand(runCmd)
}

func validateRunUserFlag(changed bool, user string) error {
	if changed && strings.TrimSpace(user) == "" {
		return fmt.Errorf("flag '--user' cannot be empty (omit --user for SYSTEM, pass --user for active session, or use --user=<username>)")
	}
	return nil
}

// formatCommandLine 权威重构命令行参数
// 1. 若仅有 1 个参数，说明用户传入的是整句单字符串命令（如 cw run "git status"），原样保留；
// 2. 若有多个参数（平铺参数或通过 -- 隔离的参数），使用 Windows 标准参数规范对含空格、制表符或双引号的参数安全添加引号与转义，
//    彻底消除直接 strings.Join 导致的参数边界崩溃与引号丢失缺陷。
func formatCommandLine(args []string) string {
	if len(args) == 0 {
		return ""
	}
	if len(args) == 1 {
		return args[0]
	}
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = escapeArg(arg)
	}
	return strings.Join(escaped, " ")
}

// escapeArg 遵循微软 MSDN 标准规范 (ms880421) 转义 Windows 命令行参数
func escapeArg(s string) string {
	if len(s) == 0 {
		return `""`
	}
	// 检查是否首尾已是双引号且长度 >= 2
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s
	}
	needsQuotes := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '"' {
			needsQuotes = true
			break
		}
	}
	if !needsQuotes {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + 8)
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		default:
			slashes = 0
			b.WriteByte(c)
		case '\\':
			slashes++
			b.WriteByte(c)
		case '"':
			for ; slashes > 0; slashes-- {
				b.WriteByte('\\')
			}
			b.WriteString(`\"`)
		}
	}
	for ; slashes > 0; slashes-- {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

