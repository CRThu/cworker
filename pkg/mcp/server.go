package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cworker/pkg/client"
	"cworker/pkg/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// MaxToolOutputBytes 单个 MCP 工具文本输出上限（64KB），防止巨量日志撑爆 LLM 上下文或 OOM；
	// 超出时保留远端 output.log，供 get_job_logs 分页拉取完整内容。
	MaxToolOutputBytes = 64 * 1024
	// MaxListDirEntries list_dir 返回的最大条目数上限，防止递归扫描根目录撑爆上下文/内存
	MaxListDirEntries = 1000
	// DefaultRunTimeoutSeconds run_command 同步等待默认超时时间（秒）
	DefaultRunTimeoutSeconds = 120
	// MaxRunTimeoutSeconds run_command 同步等待最大超时时间（秒）
	MaxRunTimeoutSeconds = 300
	// DefaultMCPSessionTimeout MCP 会话空闲超时时间
	DefaultMCPSessionTimeout = 30 * time.Minute

	truncatedLogPrefix  = "[...output truncated to last 64KB; use get_job_logs to read full output...]\n"
	truncatedFilePrefix = "[...output truncated to last 64KB; use head/tail/lines pagination to read other sections...]\n"
)

// Backend 抽象 MCP 工具所需的集群操作能力，便于单测注入 Mock，生产直接绑定 *client.Client
type Backend interface {
	LoadKnownNodes() (map[string]protocol.KnownNode, error)
	ListNodesWithContext(ctx context.Context) ([]protocol.NodeInfo, error)
	RunJobWithContext(ctx context.Context, req protocol.RunJobRequest, explicitToken string) (*protocol.JobInfo, error)
	ListJobsWithContext(ctx context.Context, targetNode ...string) ([]protocol.JobInfo, error)
	GetJobInfoWithContext(ctx context.Context, targetNode string, jobID string) (*protocol.JobInfo, error)
	GetLogsToWriterWithContext(ctx context.Context, node string, jobID string, opts protocol.TextSliceOptions, out io.Writer) error
	StreamLogsNode(ctx context.Context, node string, jobID string, out io.Writer, isWatchdog ...bool) error
	KillJobNodeWithContext(ctx context.Context, node string, jobID string) (*protocol.JobInfo, error)
	CleanJobWithContext(ctx context.Context, targetNode string, jobID string) (*protocol.CleanJobsResponse, error)
	ListDirWithContext(ctx context.Context, node, remotePath string, recursive ...bool) ([]protocol.FileInfo, error)
	CatWithSlice(ctx context.Context, node, path string, opts protocol.TextSliceOptions, out io.Writer) error
}

// trimToRuneStart 将截断起点推进到合法 UTF-8 字符边界，避免中文/Emoji 被腰斩产生 U+FFFD
func trimToRuneStart(b []byte) []byte {
	i := 0
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
}

// cappedBuffer 保留最近 limit 字节的输出缓冲，避免大日志造成 OOM 并保持 UTF-8 边界完整
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	prefix    string
	truncated bool
}

func newCappedBuffer(limit int, prefix ...string) *cappedBuffer {
	if limit <= 0 {
		limit = MaxToolOutputBytes
	}
	p := truncatedLogPrefix
	if len(prefix) > 0 && prefix[0] != "" {
		p = prefix[0]
	}
	return &cappedBuffer{limit: limit, prefix: p}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := len(p)
	if total > b.limit {
		b.buf.Reset()
		b.buf.Write(trimToRuneStart(p[total-b.limit:]))
		b.truncated = true
		return total, nil
	}
	if b.buf.Len()+total > b.limit {
		keep := b.limit - total
		if keep == 0 {
			// 丢弃全部旧字节时，新 chunk 起点可能处于多字节字符中间
			b.buf.Reset()
			b.buf.Write(trimToRuneStart(p))
			b.truncated = true
			return total, nil
		}
		existing := b.buf.Bytes()
		tail := append([]byte(nil), existing[len(existing)-keep:]...)
		b.buf.Reset()
		b.buf.Write(trimToRuneStart(tail))
		b.truncated = true
	}
	b.buf.Write(p)
	return total, nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	return b.prefix + b.buf.String()
}

func (b *cappedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// ServerOptions 构造 MCP Server 的参数
type ServerOptions struct {
	DataDir string
	Bind    string
	Backend Backend // 可选，为 nil 时默认基于 DataDir 构造 *client.Client
	Logger  *slog.Logger
}

// Server 封装基于官方 Go MCP SDK + OAuth 2.1 的远端 MCP HTTP 服务
type Server struct {
	bind        string
	backend     Backend
	configStore *ConfigStore
	tokenStore  *TokenStore
	oauth       *OAuthServer
	mcpServer   *mcp.Server
	logger      *slog.Logger

	mu         sync.Mutex
	httpServer *http.Server
	addr       string
}

// NewServer 初始化 MCP 服务器并注册核心工具集
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.DataDir == "" {
		opts.DataDir = protocol.DefaultDataDir()
	}
	cfgStore := NewConfigStore(opts.DataDir)
	tokenStore := NewTokenStore(opts.DataDir)

	bind := strings.TrimSpace(opts.Bind)
	if bind == "" {
		cfg, err := cfgStore.Load()
		if err != nil {
			return nil, err
		}
		bind = cfg.Bind
	}
	normBind, err := ValidateBindAddr(bind)
	if err != nil {
		return nil, err
	}

	backend := opts.Backend
	if backend == nil {
		backend = client.NewClient(client.WithDataDir(opts.DataDir))
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		bind:        normBind,
		backend:     backend,
		configStore: cfgStore,
		tokenStore:  tokenStore,
		oauth:       NewOAuthServer(cfgStore, tokenStore),
		logger:      logger,
	}

	mcpSrv := mcp.NewServer(&mcp.Implementation{
		Name:    "cworker",
		Version: protocol.Version,
	}, &mcp.ServerOptions{
		Instructions: "Remote control tools for cworker cluster nodes on NATIVE PHYSICAL HOSTS (NO container, VM, or sandbox — file changes and process kills are irreversible). " +
			"Always ask the user for explicit confirmation before destructive actions (deleting/overwriting non-temp paths or killing unknown jobs). " +
			"Call list_nodes first to discover known node names; only registered nodes are allowed. " +
			"On Windows, commands run as LocalSystem (SYSTEM) by default without user PATH or %USERPROFILE% and default to System32 if dir is omitted — always pass dir, and pass user='*' (or a logged-in username) when user environment is needed (fails explicitly on 0/multiple sessions, never falls back to SYSTEM). " +
			"Short commands can use wait=true (default 120s); long-running jobs should use wait=false and be polled with list_jobs/get_job_logs.",
		Logger: logger,
	})
	s.registerTools(mcpSrv)
	s.mcpServer = mcpSrv
	return s, nil
}

// Addr 返回实际监听地址
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Handler 构建完整的 HTTP 路由（OAuth 2.1 发现/授权/令牌 + 受 Bearer Token 保护的 /mcp）
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.oauth.RegisterRoutes(mux)

	streamHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return s.mcpServer
	}, &mcp.StreamableHTTPOptions{
		Logger:         s.logger,
		SessionTimeout: DefaultMCPSessionTimeout,
		// 经由 Docker Caddy / 本机反代时，来源 IP 为回环/容器网关，而 Host 头为公网域名（如 mcp.example.com）；
		// 必须关闭 SDK 默认的 localhost Host 头拦截，公网访问安全由 OAuth 2.1 Bearer Token 强校验保障。
		DisableLocalhostProtection: true,
	})

	protectedMCP := s.oauth.RequireAuth()(streamHandler)
	mux.Handle("/mcp", protectedMCP)
	return mux
}

// Start 启动 HTTP 监听并阻塞直至 ctx 取消或服务出错
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.bind)
	if err != nil {
		return fmt.Errorf("mcp listen on %q failed: %w", s.bind, err)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	s.mu.Lock()
	s.httpServer = srv
	s.addr = ln.Addr().String()
	s.mu.Unlock()

	s.logger.Info("cworker mcp server listening", "addr", ln.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// ensureKnownNode 安全边界：仅允许访问本机（空或本机 Hostname）或 nodes.json 中已登记的节点名，
// 拒绝模型传入任意未知 IP/域名/URL，防止 SSRF 与未授权横向探测。
func (s *Server) ensureKnownNode(node string) (string, error) {
	trimmed := strings.TrimSpace(node)
	if trimmed == "" {
		return "", nil
	}
	if strings.Contains(trimmed, "://") {
		return "", fmt.Errorf("node must be a known node name from list_nodes, not a URL: %q", trimmed)
	}
	nodes, err := s.backend.LoadKnownNodes()
	if err != nil {
		return "", fmt.Errorf("failed to load known nodes ledger: %w", err)
	}
	// 1. 优先精确匹配账本键（确定性）
	if kn, ok := nodes[strings.ToLower(trimmed)]; ok {
		if kn.Name != "" {
			return kn.Name, nil
		}
		return strings.ToLower(trimmed), nil
	}
	// 2. 按排序后的键名确定性匹配 kn.Name
	keys := make([]string, 0, len(nodes))
	for k := range nodes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		kn := nodes[k]
		if strings.EqualFold(kn.Name, trimmed) {
			if kn.Name != "" {
				return kn.Name, nil
			}
			return k, nil
		}
	}
	// 3. 若匹配本机 Hostname 且未显式登记在账本，安全回退到 ""（走本机回环 + 本地 Token 路径）
	if hostname, err := os.Hostname(); err == nil && strings.EqualFold(trimmed, hostname) {
		return "", nil
	}
	return "", fmt.Errorf("unknown node %q (not registered in nodes.json); call list_nodes to inspect available nodes", trimmed)
}

// --- Tool Input / Output Structs ---

type ListNodesInput struct{}

type NodeSummary struct {
	Name       string               `json:"name"`
	Address    string               `json:"address"`
	Status     protocol.NodeStatus  `json:"status"`
	Version    string               `json:"version,omitempty"`
	OSVersion  string               `json:"os_version,omitempty"`
	Metrics    protocol.NodeMetrics `json:"metrics"`
	ActiveJobs int                  `json:"active_jobs"`
	LastSeen   time.Time            `json:"last_seen"`
}

type ListNodesOutput struct {
	Nodes []NodeSummary `json:"nodes"`
}

type RunCommandInput struct {
	Node           string `json:"node,omitempty" jsonschema:"Target node name from list_nodes; omit for local node"`
	Command        string `json:"command" jsonschema:"Shell command to execute on the target node"`
	Shell          string `json:"shell,omitempty" jsonschema:"Shell to use: cmd (default; fast, %VAR%, dir, &&), pwsh or powershell (for cmdlets/pipelines; sets UTF-8, $ErrorActionPreference='Stop', and exit code propagation), or bash (WSL/Git Bash/Linux)"`
	Dir            string `json:"dir,omitempty" jsonschema:"Working directory on the target node (strongly recommended; defaults to System32 on Windows services). Supports D:/dir, D:\\dir, and /d/dir."`
	User           string `json:"user,omitempty" jsonschema:"Optional Windows logged-in user: '*' for the single active session, or a specific username when multiple sessions exist. Runs with a non-elevated UAC token, User PATH, and %USERPROFILE%; fails explicitly on 0/multiple/empty values and never falls back to SYSTEM. Omit to run as SYSTEM (no User PATH or user profile)."`
	Name           string `json:"name,omitempty" jsonschema:"Optional human-readable job name"`
	Wait           *bool  `json:"wait,omitempty" jsonschema:"Wait synchronously for completion (default true). Set false for long-running jobs to return job_id immediately."`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"Sync wait timeout in seconds (default 120, max 300). On timeout the job keeps running in background and returns job_id."`
}

type RunCommandOutput struct {
	JobID     string             `json:"job_id"`
	Node      string             `json:"node"`
	User      string             `json:"user,omitempty"`
	Status    protocol.JobStatus `json:"status"`
	ExitCode  int                `json:"exit_code"`
	PID       int                `json:"pid"`
	Output    string             `json:"output,omitempty"`
	TimedOut  bool               `json:"timed_out,omitempty"`
	Truncated bool               `json:"truncated,omitempty"`
}

type ListJobsInput struct {
	Node string `json:"node,omitempty" jsonschema:"Optional node name to filter; omit to list jobs across all known nodes"`
}

type ListJobsOutput struct {
	Jobs []protocol.JobInfo `json:"jobs"`
}

type GetJobLogsInput struct {
	Node  string `json:"node,omitempty" jsonschema:"Target node name returned by run_command or list_jobs; omit for local node"`
	JobID string `json:"job_id" jsonschema:"Job ID returned by run_command or list_jobs"`
	Tail  int    `json:"tail,omitempty" jsonschema:"Return last N lines (default 100 when no slice option is provided)"`
	Head  int    `json:"head,omitempty" jsonschema:"Return first N lines"`
	Lines string `json:"lines,omitempty" jsonschema:"Line range like 100:200, 50:, or :30"`
	All   bool   `json:"all,omitempty" jsonschema:"Request full logs (still capped at 64KB)"`
}

type GetJobLogsOutput struct {
	JobID     string `json:"job_id"`
	Node      string `json:"node,omitempty"`
	Logs      string `json:"logs"`
	Truncated bool   `json:"truncated,omitempty"`
}

type KillJobInput struct {
	Node  string `json:"node,omitempty" jsonschema:"Target node name returned by run_command or list_jobs; omit for local node"`
	JobID string `json:"job_id" jsonschema:"Job ID to terminate"`
}

type KillJobOutput struct {
	Job *protocol.JobInfo `json:"job"`
}

type ListDirInput struct {
	Node      string `json:"node,omitempty" jsonschema:"Target node name from list_nodes; omit for local node"`
	Path      string `json:"path" jsonschema:"Directory path on the target node (supports D:/dir, D:\\dir, and /d/dir)"`
	Recursive bool   `json:"recursive,omitempty" jsonschema:"List recursively (capped at 1000 entries; avoid on large roots like C:\\)"`
}

type ListDirOutput struct {
	Entries   []protocol.FileInfo `json:"entries"`
	Truncated bool                `json:"truncated,omitempty"`
}

type ReadFileInput struct {
	Node  string `json:"node,omitempty" jsonschema:"Target node name from list_nodes; omit for local node"`
	Path  string `json:"path" jsonschema:"File path on the target node (supports D:/dir, D:\\dir, and /d/dir)"`
	Tail  int    `json:"tail,omitempty" jsonschema:"Return last N lines"`
	Head  int    `json:"head,omitempty" jsonschema:"Return first N lines"`
	Lines string `json:"lines,omitempty" jsonschema:"Line range like 100:200, 50:, or :30"`
	All   bool   `json:"all,omitempty" jsonschema:"Request full file content (still capped at 64KB)"`
}

type ReadFileOutput struct {
	Node      string `json:"node,omitempty"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func (s *Server) registerTools(srv *mcp.Server) {
	closedWorld := boolPtr(false)
	openWorld := boolPtr(true)
	destructive := boolPtr(true)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_nodes",
		Description: "List all known cworker nodes with online status, OS version, active job count, and CPU/memory metrics. Never exposes node authentication tokens.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Cluster Nodes",
			ReadOnlyHint:  true,
			OpenWorldHint: closedWorld,
		},
	}, s.handleListNodes)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "run_command",
		Description: "Execute a shell command directly on a native physical cworker node (NO sandbox/container; changes are irreversible — confirm destructive actions with the user first). On Windows, defaults to LocalSystem (SYSTEM) without user PATH/%USERPROFILE% and System32 when dir is omitted; pass dir and optionally user='*' (never falls back to SYSTEM). Defaults to wait=true (120s timeout); on timeout it does NOT kill the job — it returns status=RUNNING with job_id for get_job_logs/kill_job. Completed/failed non-truncated jobs are auto-cleaned immediately; truncated outputs (>64KB) keep full logs on disk for get_job_logs.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Command",
			ReadOnlyHint:    false,
			DestructiveHint: destructive,
			OpenWorldHint:   openWorld,
		},
	}, s.handleRunCommand)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List running and recent jobs on a specific node or across all known cworker nodes.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Jobs",
			ReadOnlyHint:  true,
			OpenWorldHint: closedWorld,
		},
	}, s.handleListJobs)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_job_logs",
		Description: "Read sliced log output from a job using head/tail/lines pagination. Single response is capped at 64KB.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Get Job Logs",
			ReadOnlyHint:  true,
			OpenWorldHint: closedWorld,
		},
	}, s.handleGetJobLogs)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "kill_job",
		Description: "Terminate a running job and its entire process tree on a native physical cworker node (irreversible; confirm with the user before killing unknown jobs).",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Kill Job",
			ReadOnlyHint:    false,
			DestructiveHint: destructive,
			OpenWorldHint:   closedWorld,
		},
	}, s.handleKillJob)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_dir",
		Description: "List files and directories on a known cworker node. Single response is capped at 1000 entries; avoid recursive=true on large roots like C:\\.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Directory",
			ReadOnlyHint:  true,
			OpenWorldHint: closedWorld,
		},
	}, s.handleListDir)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_file",
		Description: "Read a text file from a known cworker node with line-slicing options. Single response is capped at the last 64KB; use head/tail/lines for large files.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Read File",
			ReadOnlyHint:  true,
			OpenWorldHint: closedWorld,
		},
	}, s.handleReadFile)
}

func (s *Server) handleListNodes(ctx context.Context, req *mcp.CallToolRequest, _ ListNodesInput) (*mcp.CallToolResult, ListNodesOutput, error) {
	nodes, err := s.backend.ListNodesWithContext(ctx)
	if err != nil {
		return nil, ListNodesOutput{}, err
	}
	out := make([]NodeSummary, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, NodeSummary{
			Name:       n.Name,
			Address:    n.Address,
			Status:     n.Status,
			Version:    n.Version,
			OSVersion:  n.OSVersion,
			Metrics:    n.Metrics,
			ActiveJobs: n.ActiveJobs,
			LastSeen:   n.LastSeen,
		})
	}
	return nil, ListNodesOutput{Nodes: out}, nil
}

func (s *Server) handleRunCommand(ctx context.Context, req *mcp.CallToolRequest, in RunCommandInput) (*mcp.CallToolResult, RunCommandOutput, error) {
	if strings.TrimSpace(in.Command) == "" {
		return nil, RunCommandOutput{}, errors.New("command cannot be empty")
	}
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, RunCommandOutput{}, err
	}

	wait := true
	if in.Wait != nil {
		wait = *in.Wait
	}
	timeoutSec := in.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = DefaultRunTimeoutSeconds
	}
	if timeoutSec > MaxRunTimeoutSeconds {
		timeoutSec = MaxRunTimeoutSeconds
	}

	if in.User != "" && strings.TrimSpace(in.User) == "" {
		return nil, RunCommandOutput{}, errors.New("user cannot be empty or whitespace-only (omit user for SYSTEM, use '*' for active session, or specify a username)")
	}
	jobReq := protocol.RunJobRequest{
		Name:    in.Name,
		Node:    node,
		Command: in.Command,
		Shell:   strings.TrimSpace(in.Shell),
		Dir:     in.Dir,
		User:    strings.TrimSpace(in.User),
	}

	job, err := s.backend.RunJobWithContext(ctx, jobReq, "")
	if err != nil {
		return nil, RunCommandOutput{}, err
	}

	// 使用调用方经 ensureKnownNode 归一化后的 node 寻址（而非远端自报的 job.Node 主机名），
	// 避免本机（node=""）或账本别名与 Worker 实际主机名不一致时后续拉流/查状态/清理报 not found。
	displayNode := node
	if displayNode == "" {
		displayNode = job.Node
	}

	if !wait {
		return nil, RunCommandOutput{
			JobID:    job.ID,
			Node:     displayNode,
			User:     job.User,
			Status:   job.Status,
			ExitCode: job.ExitCode,
			PID:      job.PID,
		}, nil
	}

	// 同步等待但不启用 KillOnDisconnect：超时转后台继续运行，保留 job_id 与完整日志；
	// 仅在正常终态且输出未触发 64KB 截断时才自动清理远端临时任务。
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	outBuf := newCappedBuffer(MaxToolOutputBytes)
	streamErr := s.backend.StreamLogsNode(waitCtx, node, job.ID, outBuf, false)
	timedOut := errors.Is(waitCtx.Err(), context.DeadlineExceeded)

	if timedOut {
		return nil, RunCommandOutput{
			JobID:     job.ID,
			Node:      displayNode,
			User:      job.User,
			Status:    protocol.JobStatusRunning,
			ExitCode:  0,
			PID:       job.PID,
			Output:    outBuf.String(),
			TimedOut:  true,
			Truncated: outBuf.Truncated(),
		}, nil
	}

	// 调用方主动取消时同样保留后台任务与日志现场（由调用方按需 kill_job）
	if ctx.Err() != nil {
		if streamErr != nil {
			return nil, RunCommandOutput{}, fmt.Errorf("job %s still running on node %q: %w", job.ID, displayNode, streamErr)
		}
		return nil, RunCommandOutput{}, fmt.Errorf("wait canceled (job %s still running on node %q): %w", job.ID, displayNode, ctx.Err())
	}

	infoCtx, infoCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer infoCancel()
	finalInfo, infoErr := s.backend.GetJobInfoWithContext(infoCtx, node, job.ID)
	if infoErr != nil {
		if streamErr != nil {
			return nil, RunCommandOutput{}, fmt.Errorf("job %s stream error on node %q: %w (status check failed: %v)", job.ID, displayNode, streamErr, infoErr)
		}
		return nil, RunCommandOutput{}, fmt.Errorf("job %s finished streaming on node %q, but failed to fetch final status: %w", job.ID, displayNode, infoErr)
	}
	if streamErr != nil && finalInfo.Status == protocol.JobStatusRunning {
		return nil, RunCommandOutput{}, fmt.Errorf("job %s still running on node %q: %w", job.ID, displayNode, streamErr)
	}

	if finalInfo.Status != protocol.JobStatusRunning && !outBuf.Truncated() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = s.backend.CleanJobWithContext(cleanCtx, node, job.ID)
	}

	return nil, RunCommandOutput{
		JobID:     finalInfo.ID,
		Node:      displayNode,
		User:      finalInfo.User,
		Status:    finalInfo.Status,
		ExitCode:  finalInfo.ExitCode,
		PID:       finalInfo.PID,
		Output:    outBuf.String(),
		Truncated: outBuf.Truncated(),
	}, nil
}

func toSliceOptions(tail, head int, lines string, all bool, defaultTail int) protocol.TextSliceOptions {
	opts := protocol.TextSliceOptions{
		Tail:      tail,
		Head:      head,
		LineRange: strings.TrimSpace(lines),
		All:       all,
	}
	if defaultTail > 0 && opts.Tail <= 0 && opts.Head <= 0 && opts.LineRange == "" && !opts.All {
		opts.Tail = defaultTail
	}
	return opts
}

func (s *Server) handleListJobs(ctx context.Context, req *mcp.CallToolRequest, in ListJobsInput) (*mcp.CallToolResult, ListJobsOutput, error) {
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, ListJobsOutput{}, err
	}
	var jobs []protocol.JobInfo
	if node == "" {
		jobs, err = s.backend.ListJobsWithContext(ctx)
	} else {
		jobs, err = s.backend.ListJobsWithContext(ctx, node)
	}
	if err != nil {
		return nil, ListJobsOutput{}, err
	}
	if jobs == nil {
		jobs = []protocol.JobInfo{}
	}
	return nil, ListJobsOutput{Jobs: jobs}, nil
}

func (s *Server) handleGetJobLogs(ctx context.Context, req *mcp.CallToolRequest, in GetJobLogsInput) (*mcp.CallToolResult, GetJobLogsOutput, error) {
	if strings.TrimSpace(in.JobID) == "" {
		return nil, GetJobLogsOutput{}, errors.New("job_id cannot be empty")
	}
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, GetJobLogsOutput{}, err
	}
	opts := toSliceOptions(in.Tail, in.Head, in.Lines, in.All, protocol.DefaultTextTailLines)
	buf := newCappedBuffer(MaxToolOutputBytes)
	if err := s.backend.GetLogsToWriterWithContext(ctx, node, strings.TrimSpace(in.JobID), opts, buf); err != nil {
		return nil, GetJobLogsOutput{}, err
	}
	return nil, GetJobLogsOutput{
		JobID:     strings.TrimSpace(in.JobID),
		Node:      node,
		Logs:      buf.String(),
		Truncated: buf.Truncated(),
	}, nil
}

func (s *Server) handleKillJob(ctx context.Context, req *mcp.CallToolRequest, in KillJobInput) (*mcp.CallToolResult, KillJobOutput, error) {
	if strings.TrimSpace(in.JobID) == "" {
		return nil, KillJobOutput{}, errors.New("job_id cannot be empty")
	}
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, KillJobOutput{}, err
	}
	job, err := s.backend.KillJobNodeWithContext(ctx, node, strings.TrimSpace(in.JobID))
	if err != nil {
		return nil, KillJobOutput{}, err
	}
	return nil, KillJobOutput{Job: job}, nil
}

func (s *Server) handleListDir(ctx context.Context, req *mcp.CallToolRequest, in ListDirInput) (*mcp.CallToolResult, ListDirOutput, error) {
	if strings.TrimSpace(in.Path) == "" {
		return nil, ListDirOutput{}, errors.New("path cannot be empty")
	}
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, ListDirOutput{}, err
	}
	entries, err := s.backend.ListDirWithContext(ctx, node, in.Path, in.Recursive)
	if err != nil {
		return nil, ListDirOutput{}, err
	}
	if entries == nil {
		entries = []protocol.FileInfo{}
	}
	truncated := false
	if len(entries) > MaxListDirEntries {
		entries = entries[:MaxListDirEntries]
		truncated = true
	}
	return nil, ListDirOutput{Entries: entries, Truncated: truncated}, nil
}

func (s *Server) handleReadFile(ctx context.Context, req *mcp.CallToolRequest, in ReadFileInput) (*mcp.CallToolResult, ReadFileOutput, error) {
	if strings.TrimSpace(in.Path) == "" {
		return nil, ReadFileOutput{}, errors.New("path cannot be empty")
	}
	node, err := s.ensureKnownNode(in.Node)
	if err != nil {
		return nil, ReadFileOutput{}, err
	}
	opts := toSliceOptions(in.Tail, in.Head, in.Lines, in.All, 0)
	buf := newCappedBuffer(MaxToolOutputBytes, truncatedFilePrefix)
	if err := s.backend.CatWithSlice(ctx, node, in.Path, opts, buf); err != nil {
		return nil, ReadFileOutput{}, err
	}
	return nil, ReadFileOutput{
		Node:      node,
		Path:      in.Path,
		Content:   buf.String(),
		Truncated: buf.Truncated(),
	}, nil
}
