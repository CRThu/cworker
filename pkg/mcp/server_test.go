package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"cworker/pkg/client"
	"cworker/pkg/process"
	"cworker/pkg/protocol"
	"cworker/pkg/worker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mockBackend struct {
	mu           sync.Mutex
	knownNodes   map[string]protocol.KnownNode
	nodes        []protocol.NodeInfo
	jobs         []protocol.JobInfo
	killedIDs    []string
	cleanedIDs   []string
	lastRunReq      protocol.RunJobRequest
	lastStreamNode  string
	lastInfoNode    string
	lastCleanNode   string
	reportedJobNode string
	lastLogOpts     protocol.TextSliceOptions
	lastCatOpts  protocol.TextSliceOptions
	streamOutput   string
	streamBlock    bool
	streamNilOnCtx bool
	streamErr      error
	jobStatus      protocol.JobStatus
	jobInfoErr     error
	logOutput      string
	catOutput    string
	runJobErr    error
	dirEntries   []protocol.FileInfo
}

func (m *mockBackend) LoadKnownNodes() (map[string]protocol.KnownNode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string]protocol.KnownNode, len(m.knownNodes))
	for k, v := range m.knownNodes {
		cp[k] = v
	}
	return cp, nil
}

func (m *mockBackend) ListNodesWithContext(ctx context.Context) ([]protocol.NodeInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.NodeInfo(nil), m.nodes...), nil
}

func (m *mockBackend) RunJobWithContext(ctx context.Context, req protocol.RunJobRequest, _ string) (*protocol.JobInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runJobErr != nil {
		return nil, m.runJobErr
	}
	m.lastRunReq = req
	reported := m.reportedJobNode
	if reported == "" {
		reported = req.Node
	}
	return &protocol.JobInfo{
		ID:      "job-deadbeef",
		Name:    req.Name,
		Node:    reported,
		Command: req.Command,
		Status:  protocol.JobStatusRunning,
		PID:     4321,
	}, nil
}

func (m *mockBackend) ListJobsWithContext(ctx context.Context, targetNode ...string) ([]protocol.JobInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(targetNode) == 0 || targetNode[0] == "" {
		return append([]protocol.JobInfo(nil), m.jobs...), nil
	}
	var out []protocol.JobInfo
	for _, j := range m.jobs {
		if j.Node == targetNode[0] {
			out = append(out, j)
		}
	}
	return out, nil
}

func (m *mockBackend) GetJobInfoWithContext(ctx context.Context, targetNode, jobID string) (*protocol.JobInfo, error) {
	m.mu.Lock()
	m.lastInfoNode = targetNode
	st := m.jobStatus
	infoErr := m.jobInfoErr
	m.mu.Unlock()
	if infoErr != nil {
		return nil, infoErr
	}
	if st == "" {
		st = protocol.JobStatusCompleted
	}
	return &protocol.JobInfo{
		ID:       jobID,
		Node:     targetNode,
		Status:   st,
		ExitCode: 0,
		PID:      4321,
	}, nil
}

func (m *mockBackend) GetLogsToWriterWithContext(ctx context.Context, node, jobID string, opts protocol.TextSliceOptions, out io.Writer) error {
	m.mu.Lock()
	m.lastLogOpts = opts
	text := m.logOutput
	m.mu.Unlock()
	_, err := out.Write([]byte(text))
	return err
}

func (m *mockBackend) StreamLogsNode(ctx context.Context, node, jobID string, out io.Writer, isWatchdog ...bool) error {
	m.mu.Lock()
	m.lastStreamNode = node
	text := m.streamOutput
	block := m.streamBlock
	nilOnCtx := m.streamNilOnCtx
	err := m.streamErr
	m.mu.Unlock()
	if text != "" {
		_, _ = out.Write([]byte(text))
	}
	if block {
		<-ctx.Done()
		if nilOnCtx {
			return nil
		}
		return ctx.Err()
	}
	return err
}

func (m *mockBackend) KillJobNodeWithContext(ctx context.Context, node, jobID string) (*protocol.JobInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.killedIDs = append(m.killedIDs, jobID)
	return &protocol.JobInfo{ID: jobID, Node: node, Status: protocol.JobStatusStopped, ExitCode: -1}, nil
}

func (m *mockBackend) CleanJobWithContext(ctx context.Context, targetNode, jobID string) (*protocol.CleanJobsResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCleanNode = targetNode
	m.cleanedIDs = append(m.cleanedIDs, jobID)
	return &protocol.CleanJobsResponse{CleanedCount: 1}, nil
}

func (m *mockBackend) ListDirWithContext(ctx context.Context, node, remotePath string, recursive ...bool) ([]protocol.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.FileInfo(nil), m.dirEntries...), nil
}

func (m *mockBackend) CatWithSlice(ctx context.Context, node, path string, opts protocol.TextSliceOptions, out io.Writer) error {
	m.mu.Lock()
	m.lastCatOpts = opts
	text := m.catOutput
	m.mu.Unlock()
	_, err := out.Write([]byte(text))
	return err
}

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func connectMCPViaOAuth(t *testing.T, srv *Server) (*mcp.ClientSession, *httptest.Server, string) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	if _, err := srv.configStore.Enable(ts.URL, "127.0.0.1:0"); err != nil {
		t.Fatalf("enable failed: %v", err)
	}
	gen, err := srv.configStore.AddClient("test-client", AddClientOptions{RedirectURIs: []string{"https://gemini.google.com/oauth/callback"}})
	if err != nil {
		t.Fatalf("add client failed: %v", err)
	}

	verifier, challenge := pkcePair("0123456789abcdefghijklmnopqrstuvwxyz_ABCDEFGH")
	redirectURI := "https://gemini.google.com/oauth/callback"
	code := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "st-mcp")

	tokResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatalf("token exchange failed: %v", err)
	}
	defer tokResp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil {
		t.Fatal(err)
	}

	cli := mcp.NewClient(&mcp.Implementation{Name: "test-mcp-client", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerRoundTripper{token: tok.AccessToken}},
	}
	session, err := cli.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("MCP client connect failed: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, ts, tok.AccessToken
}

func TestCappedBuffer_AndTruncation(t *testing.T) {
	buf := newCappedBuffer(10)
	_, _ = buf.Write([]byte("12345"))
	if buf.Truncated() || buf.String() != "12345" {
		t.Fatalf("unexpected buf: %q truncated=%v", buf.String(), buf.Truncated())
	}
	_, _ = buf.Write([]byte("67890"))
	if buf.Truncated() || buf.String() != "1234567890" {
		t.Fatalf("exact limit should not truncate: %q", buf.String())
	}
	_, _ = buf.Write([]byte("AB"))
	if !buf.Truncated() || !strings.HasSuffix(buf.String(), "34567890AB") {
		t.Fatalf("rolling cap mismatch: %q", buf.String())
	}
	_, _ = buf.Write([]byte("0123456789XYZ"))
	if !buf.Truncated() || !strings.HasSuffix(buf.String(), "3456789XYZ") {
		t.Fatalf("single oversized write mismatch: %q", buf.String())
	}

	// 并发安全
	var wg sync.WaitGroup
	cb := newCappedBuffer(64)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = cb.Write([]byte(fmt.Sprintf("w%d-%d ", id, j)))
			}
		}(i)
	}
	wg.Wait()
	if !cb.Truncated() {
		t.Fatal("expected concurrent buffer to truncate")
	}

	// 多字节 UTF-8（中文）截断边界完整性
	utfBuf := newCappedBuffer(7)
	_, _ = utfBuf.Write([]byte("你好世界")) // 12 bytes, 3 bytes per rune
	gotUTF := strings.TrimPrefix(utfBuf.String(), truncatedLogPrefix)
	if !utfBuf.Truncated() || !utf8.ValidString(gotUTF) || gotUTF != "世界" {
		t.Fatalf("UTF-8 truncation corrupted rune: truncated=%v valid=%v got=%q", utfBuf.Truncated(), utf8.ValidString(gotUTF), gotUTF)
	}

	// 新 chunk 长度恰好等于 limit 且开头是续接字节时，同样不能破坏 UTF-8 边界
	exactBuf := newCappedBuffer(6)
	_, _ = exactBuf.Write([]byte("abcd"))
	_, _ = exactBuf.Write([]byte("世界")[1:]) // 5 bytes starting mid-rune
	_, _ = exactBuf.Write([]byte("x"))
	if !utf8.ValidString(exactBuf.String()) {
		t.Fatalf("exact-limit write corrupted UTF-8: %q", exactBuf.String())
	}

	// read_file 专用前缀不得引导调用 get_job_logs
	fileBuf := newCappedBuffer(4, truncatedFilePrefix)
	_, _ = fileBuf.Write([]byte("123456"))
	if !strings.HasPrefix(fileBuf.String(), truncatedFilePrefix) || strings.Contains(fileBuf.String(), "get_job_logs") {
		t.Fatalf("unexpected file truncation prefix: %q", fileBuf.String())
	}
}

func TestMCPServer_MockAllToolsAndSSRF(t *testing.T) {
	dir := t.TempDir()
	secretNodeToken := "SUPER_SECRET_NODE_TOKEN_NEVER_LEAK"
	mb := &mockBackend{
		knownNodes: map[string]protocol.KnownNode{
			"alpha": {Name: "alpha", Target: "10.0.0.2:19000", Token: secretNodeToken},
		},
		nodes: []protocol.NodeInfo{
			{Name: "alpha", Address: "10.0.0.2:19000", Status: protocol.NodeStatusOnline, ActiveJobs: 1},
		},
		jobs: []protocol.JobInfo{
			{ID: "job-1", Node: "alpha", Status: protocol.JobStatusRunning},
			{ID: "job-2", Node: "beta", Status: protocol.JobStatusCompleted},
		},
		streamOutput: "hello from alpha\n",
		logOutput:    strings.Repeat("L", MaxToolOutputBytes+100),
		catOutput:    "file-content-ok",
		dirEntries:   []protocol.FileInfo{{Name: "a.txt", Path: "/tmp/a.txt", Size: 12}},
	}

	srv, err := NewServer(ServerOptions{DataDir: dir, Bind: "127.0.0.1:0", Backend: mb})
	if err != nil {
		t.Fatal(err)
	}
	session, _, _ := connectMCPViaOAuth(t, srv)
	ctx := context.Background()

	// 1. 工具列表核验
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(toolsRes.Tools) != 7 {
		t.Fatalf("expected 7 tools, got %d", len(toolsRes.Tools))
	}

	// 2. list_nodes 不泄露 Token
	nodesRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_nodes"})
	if err != nil || nodesRes.IsError {
		t.Fatalf("list_nodes failed: %+v err=%v", nodesRes, err)
	}
	nodesJSON, _ := json.Marshal(nodesRes.StructuredContent)
	if strings.Contains(string(nodesJSON), secretNodeToken) {
		t.Fatal("list_nodes leaked node authentication token")
	}

	// 3. run_command 同步执行（未截断正常结束自动清理，且不设 KillOnDisconnect）
	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_command",
		Arguments: map[string]any{
			"node":    "alpha",
			"command": "echo hi",
			"shell":   "cmd",
			"dir":     "D:/work",
		},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("run_command sync failed: %+v err=%v", runRes, err)
	}
	mb.mu.Lock()
	if mb.lastRunReq.KillOnDisconnect || len(mb.cleanedIDs) != 1 || mb.cleanedIDs[0] != "job-deadbeef" {
		mb.mu.Unlock()
		t.Fatalf("expected KillOnDisconnect=false and auto clean, got req=%+v cleaned=%v", mb.lastRunReq, mb.cleanedIDs)
	}
	mb.mu.Unlock()
	runBytes, _ := json.Marshal(runRes.StructuredContent)
	var runOut RunCommandOutput
	_ = json.Unmarshal(runBytes, &runOut)
	if runOut.ExitCode != 0 || !strings.Contains(runOut.Output, "hello from alpha") {
		t.Fatalf("unexpected sync run output: %+v", runOut)
	}

	// 4. run_command 异步执行 (wait=false)
	waitFalse := false
	asyncRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_command",
		Arguments: map[string]any{
			"node":    "alpha",
			"command": "long-task",
			"wait":    waitFalse,
		},
	})
	if err != nil || asyncRes.IsError {
		t.Fatalf("run_command async failed: %+v err=%v", asyncRes, err)
	}
	var asyncOut RunCommandOutput
	bAsync, _ := json.Marshal(asyncRes.StructuredContent)
	_ = json.Unmarshal(bAsync, &asyncOut)
	if asyncOut.Status != protocol.JobStatusRunning || asyncOut.JobID != "job-deadbeef" {
		t.Fatalf("unexpected async output: %+v", asyncOut)
	}

	// 5. run_command 超时转后台：不强杀、不清理，返回 RUNNING + timed_out=true + job_id
	mb.mu.Lock()
	mb.streamBlock = true
	mb.killedIDs = nil
	mb.cleanedIDs = nil
	mb.mu.Unlock()
	timeoutRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_command",
		Arguments: map[string]any{
			"node":            "alpha",
			"command":         "sleep 999",
			"timeout_seconds": 1,
		},
	})
	if err != nil || timeoutRes.IsError {
		t.Fatalf("run_command timeout failed: %+v err=%v", timeoutRes, err)
	}
	var toOut RunCommandOutput
	bTO, _ := json.Marshal(timeoutRes.StructuredContent)
	_ = json.Unmarshal(bTO, &toOut)
	if !toOut.TimedOut || toOut.Status != protocol.JobStatusRunning || toOut.JobID != "job-deadbeef" {
		t.Fatalf("expected timed_out=true RUNNING with job_id, got %+v", toOut)
	}
	mb.mu.Lock()
	killedCount := len(mb.killedIDs)
	cleanedCount := len(mb.cleanedIDs)
	mb.streamBlock = false
	mb.mu.Unlock()
	if killedCount != 0 || cleanedCount != 0 {
		t.Fatalf("expected NO kill/clean on timeout (keep running in background), got killed=%d cleaned=%d", killedCount, cleanedCount)
	}

	// 6. list_jobs 过滤
	jobsRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_jobs",
		Arguments: map[string]any{"node": "alpha"},
	})
	if err != nil || jobsRes.IsError {
		t.Fatalf("list_jobs failed: %+v err=%v", jobsRes, err)
	}
	var jobsOut ListJobsOutput
	bJobs, _ := json.Marshal(jobsRes.StructuredContent)
	_ = json.Unmarshal(bJobs, &jobsOut)
	if len(jobsOut.Jobs) != 1 || jobsOut.Jobs[0].ID != "job-1" {
		t.Fatalf("unexpected jobs filter result: %+v", jobsOut)
	}

	// 7. get_job_logs 默认 tail=100 与 64KB 截断
	logsRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_job_logs",
		Arguments: map[string]any{"node": "alpha", "job_id": "job-1"},
	})
	if err != nil || logsRes.IsError {
		t.Fatalf("get_job_logs failed: %+v err=%v", logsRes, err)
	}
	var logsOut GetJobLogsOutput
	bLogs, _ := json.Marshal(logsRes.StructuredContent)
	_ = json.Unmarshal(bLogs, &logsOut)
	if !logsOut.Truncated || !strings.HasPrefix(logsOut.Logs, truncatedLogPrefix) {
		t.Fatalf("expected truncated logs, got len=%d truncated=%v", len(logsOut.Logs), logsOut.Truncated)
	}
	if mb.lastLogOpts.Tail != protocol.DefaultTextTailLines {
		t.Fatalf("expected default tail=%d, got %d", protocol.DefaultTextTailLines, mb.lastLogOpts.Tail)
	}

	// 8. kill_job / list_dir / read_file
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "kill_job", Arguments: map[string]any{"node": "alpha", "job_id": "job-1"}}); err != nil || res.IsError {
		t.Fatalf("kill_job failed: %+v err=%v", res, err)
	}
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_dir", Arguments: map[string]any{"node": "alpha", "path": "/tmp"}}); err != nil || res.IsError {
		t.Fatalf("list_dir failed: %+v err=%v", res, err)
	}
	readRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read_file", Arguments: map[string]any{"node": "alpha", "path": "/tmp/a.txt", "head": 20}})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file failed: %+v err=%v", readRes, err)
	}
	if mb.lastCatOpts.Head != 20 {
		t.Fatalf("expected cat head=20, got %d", mb.lastCatOpts.Head)
	}

	// 9. SSRF 防护：未登记节点或 URL 必须全部拒绝
	for _, badNode := range []string{"http://169.254.169.254/latest/meta-data", "10.99.99.99:19000", "unregistered-node"} {
		for _, tool := range []struct {
			name string
			args map[string]any
		}{
			{"run_command", map[string]any{"node": badNode, "command": "echo x"}},
			{"list_jobs", map[string]any{"node": badNode}},
			{"get_job_logs", map[string]any{"node": badNode, "job_id": "job-1"}},
			{"kill_job", map[string]any{"node": badNode, "job_id": "job-1"}},
			{"list_dir", map[string]any{"node": badNode, "path": "."}},
			{"read_file", map[string]any{"node": badNode, "path": "a.txt"}},
		} {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.name, Arguments: tool.args})
			if err != nil {
				t.Fatalf("expected tool error (not protocol error) for %s node=%q, got %v", tool.name, badNode, err)
			}
			if !res.IsError {
				t.Fatalf("SSRF guard failed: %s allowed node=%q", tool.name, badNode)
			}
		}
	}

	// 10. 空参数报错与 backend 错透传
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "run_command", Arguments: map[string]any{"node": "alpha", "command": "   "}}); err != nil || !res.IsError {
		t.Fatalf("expected error on empty command")
	}
	mb.mu.Lock()
	mb.runJobErr = errors.New("worker unreachable")
	mb.mu.Unlock()
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "run_command", Arguments: map[string]any{"node": "alpha", "command": "echo hi"}}); err != nil || !res.IsError {
		t.Fatalf("expected tool error when backend fails")
	}
}

func TestMCPServer_RunCommandCancelTruncateAndStreamError(t *testing.T) {
	if DefaultRunTimeoutSeconds != 120 || MaxToolOutputBytes != 64*1024 {
		t.Fatalf("unexpected defaults: timeout=%d outputBytes=%d", DefaultRunTimeoutSeconds, MaxToolOutputBytes)
	}

	mb := &mockBackend{
		knownNodes: map[string]protocol.KnownNode{
			"alpha": {Name: "alpha", Target: "10.0.0.2:19000", Token: "t"},
		},
		streamBlock:    true,
		streamNilOnCtx: true, // 模拟真实 client.StreamLogsNode 在 ctx 取消时返回 nil
	}
	srv, err := NewServer(ServerOptions{DataDir: t.TempDir(), Bind: "127.0.0.1:0", Backend: mb})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 调用方取消 ctx（即使 StreamLogsNode 返回 nil）也必须返回错误并保留后台任务不强杀
	callCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	_, _, err = srv.handleRunCommand(callCtx, nil, RunCommandInput{Node: "alpha", Command: "long", TimeoutSeconds: 10})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "job-deadbeef") {
		t.Fatalf("expected context.Canceled with job_id, got %v", err)
	}
	mb.mu.Lock()
	killed := len(mb.killedIDs)
	cleaned := len(mb.cleanedIDs)
	mb.streamBlock = false
	mb.streamNilOnCtx = false
	mb.streamErr = errors.New("websocket broken")
	mb.jobStatus = protocol.JobStatusRunning
	mb.killedIDs = nil
	mb.cleanedIDs = nil
	mb.mu.Unlock()
	if killed != 0 || cleaned != 0 {
		t.Fatalf("expected NO kill/clean on cancel (keep background job & logs), got killed=%d cleaned=%d", killed, cleaned)
	}

	// 2. 流式中断且任务仍在 RUNNING 时必须报错并保留任务不强杀
	_, _, err = srv.handleRunCommand(context.Background(), nil, RunCommandInput{Node: "alpha", Command: "running-cmd"})
	if err == nil || !strings.Contains(err.Error(), "websocket broken") || !strings.Contains(err.Error(), "job-deadbeef") {
		t.Fatalf("expected stream error with job_id when job still running, got %v", err)
	}
	mb.mu.Lock()
	killedAfterErr := len(mb.killedIDs)
	mb.streamErr = nil
	mb.jobStatus = protocol.JobStatusCompleted
	mb.streamOutput = strings.Repeat("A", MaxToolOutputBytes+128)
	mb.cleanedIDs = nil
	mb.mu.Unlock()
	if killedAfterErr != 0 {
		t.Fatalf("expected NO kill on stream error while running, got %d", killedAfterErr)
	}

	// 3. 同步正常完成但输出 > 64KB 触发截断时，必须保留远端日志供 get_job_logs 分页拉取
	_, truncOut, err := srv.handleRunCommand(context.Background(), nil, RunCommandInput{Node: "alpha", Command: "big-output"})
	if err != nil {
		t.Fatalf("unexpected error on truncated output: %v", err)
	}
	if !truncOut.Truncated || truncOut.JobID != "job-deadbeef" {
		t.Fatalf("expected truncated=true with job_id, got %+v", truncOut)
	}
	mb.mu.Lock()
	cleanedAfterTrunc := len(mb.cleanedIDs)
	mb.mu.Unlock()
	if cleanedAfterTrunc != 0 {
		t.Fatalf("expected remote log preserved when output truncated, got cleaned=%d", cleanedAfterTrunc)
	}

	// 4. 流结束但 GetJobInfo 失败时必须显式报错，严禁静默返回陈旧 RUNNING/exit_code=0
	mb.mu.Lock()
	mb.streamOutput = "done"
	mb.jobInfoErr = errors.New("status endpoint unavailable")
	mb.mu.Unlock()
	if _, _, err := srv.handleRunCommand(context.Background(), nil, RunCommandInput{Node: "alpha", Command: "check-info-err"}); err == nil || !strings.Contains(err.Error(), "status endpoint unavailable") {
		t.Fatalf("expected explicit error when GetJobInfo fails, got %v", err)
	}

	// 5. Worker 自报主机名与账本别名/本机 "" 不一致时，后续拉流/查状态/清理必须继续沿用解析后的 node 寻址
	mb.mu.Lock()
	mb.jobInfoErr = nil
	mb.streamOutput = "alias-ok"
	mb.reportedJobNode = "REAL-HOSTNAME-NOT-IN-LEDGER"
	mb.lastStreamNode = "unset"
	mb.lastInfoNode = "unset"
	mb.lastCleanNode = "unset"
	mb.mu.Unlock()
	_, aliasOut, err := srv.handleRunCommand(context.Background(), nil, RunCommandInput{Node: "", Command: "echo ok"})
	if err != nil {
		t.Fatalf("expected local run with mismatched reported hostname to succeed, got %v", err)
	}
	if mb.lastStreamNode != "" || mb.lastInfoNode != "" || mb.lastCleanNode != "" {
		t.Fatalf("expected follow-up RPCs to route with resolved node \"\", got stream=%q info=%q clean=%q", mb.lastStreamNode, mb.lastInfoNode, mb.lastCleanNode)
	}
	if aliasOut.Node != "REAL-HOSTNAME-NOT-IN-LEDGER" {
		t.Fatalf("expected display node fallback to reported hostname for local run, got %q", aliasOut.Node)
	}
}

func TestMCPServer_EnsureKnownNodeAndListDirCap(t *testing.T) {
	entries := make([]protocol.FileInfo, MaxListDirEntries+5)
	for i := range entries {
		entries[i] = protocol.FileInfo{Name: fmt.Sprintf("f-%d", i)}
	}
	mb := &mockBackend{
		knownNodes: map[string]protocol.KnownNode{
			"empty-name": {Name: "", Target: "10.0.0.3:19000", Token: "t"},
		},
		dirEntries: entries,
	}
	srv, err := NewServer(ServerOptions{DataDir: t.TempDir(), Bind: "127.0.0.1:0", Backend: mb})
	if err != nil {
		t.Fatal(err)
	}

	// 空 kn.Name 不得静默回退到 ""（本机）
	got, err := srv.ensureKnownNode("empty-name")
	if err != nil || got != "empty-name" {
		t.Fatalf("expected key fallback 'empty-name', got %q err=%v", got, err)
	}
	// 本机 Hostname 未在账本中时归一化为 ""（本机回环 + Token 路径）
	if host, err := os.Hostname(); err == nil {
		gotHost, err := srv.ensureKnownNode(host)
		if err != nil || gotHost != "" {
			t.Fatalf("expected local hostname normalized to empty, got %q err=%v", gotHost, err)
		}
	}
	// list_dir 条目上限截断
	_, dirOut, err := srv.handleListDir(context.Background(), nil, ListDirInput{Path: "/tmp"})
	if err != nil || !dirOut.Truncated || len(dirOut.Entries) != MaxListDirEntries {
		t.Fatalf("expected list_dir truncated to %d, got len=%d trunc=%v err=%v", MaxListDirEntries, len(dirOut.Entries), dirOut.Truncated, err)
	}
}

func TestMCPServer_IntegrationWithRealWorker(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("worker integration test runs on windows")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port failed: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	workerData := t.TempDir()
	w, err := worker.NewWorker(worker.Config{
		Name:     "mcp-it-worker",
		BindAddr: "127.0.0.1",
		Port:     port,
		DataDir:  workerData,
	})
	if err != nil {
		t.Fatalf("NewWorker failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Start(ctx) }()

	// 等待 Worker HTTP 监听就绪
	deadline := time.Now().Add(3 * time.Second)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mcpData := t.TempDir()
	cli := client.NewClient(client.WithDataDir(mcpData))
	if err := cli.SaveKnownNode(protocol.KnownNode{
		Name:   "mcp-it-worker",
		Target: fmt.Sprintf("127.0.0.1:%d", w.Port()),
		Token:  w.Token(),
	}); err != nil {
		t.Fatalf("SaveKnownNode failed: %v", err)
	}

	// 准备测试目录与文件
	workDir := t.TempDir()
	testFile := filepath.Join(workDir, "sample.txt")
	if err := os.WriteFile(testFile, []byte("line1\nline2\nline3\n"), 0644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(ServerOptions{DataDir: mcpData, Bind: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	session, _, _ := connectMCPViaOAuth(t, srv)

	// 1. list_nodes
	nodesRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_nodes"})
	if err != nil || nodesRes.IsError {
		t.Fatalf("list_nodes failed: %+v err=%v", nodesRes, err)
	}
	bNodes, _ := json.Marshal(nodesRes.StructuredContent)
	if !strings.Contains(string(bNodes), "mcp-it-worker") || !strings.Contains(string(bNodes), "ONLINE") {
		t.Fatalf("expected mcp-it-worker ONLINE, got %s", string(bNodes))
	}
	if strings.Contains(string(bNodes), w.Token()) {
		t.Fatal("worker token leaked via list_nodes")
	}

	// 2. run_command 同步执行
	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_command",
		Arguments: map[string]any{
			"node":    "mcp-it-worker",
			"command": "echo mcp-integration-ok",
			"dir":     workDir,
		},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("run_command failed: %+v err=%v", runRes, err)
	}
	var runOut RunCommandOutput
	bRun, _ := json.Marshal(runRes.StructuredContent)
	_ = json.Unmarshal(bRun, &runOut)
	if runOut.ExitCode != 0 || !strings.Contains(runOut.Output, "mcp-integration-ok") {
		t.Fatalf("unexpected real worker run output: %+v", runOut)
	}

	// 3. list_dir
	dirRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_dir",
		Arguments: map[string]any{
			"node": "mcp-it-worker",
			"path": workDir,
		},
	})
	if err != nil || dirRes.IsError {
		t.Fatalf("list_dir failed: %+v err=%v", dirRes, err)
	}
	bDir, _ := json.Marshal(dirRes.StructuredContent)
	if !strings.Contains(string(bDir), "sample.txt") {
		t.Fatalf("expected sample.txt in list_dir: %s", string(bDir))
	}

	// 4. read_file
	readRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "read_file",
		Arguments: map[string]any{
			"node": "mcp-it-worker",
			"path": testFile,
			"tail": 2,
		},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file failed: %+v err=%v", readRes, err)
	}
	var readOut ReadFileOutput
	bRead, _ := json.Marshal(readRes.StructuredContent)
	_ = json.Unmarshal(bRead, &readOut)
	if !strings.Contains(readOut.Content, "line3") || strings.Contains(readOut.Content, "line1") {
		t.Fatalf("unexpected sliced read_file output: %+v", readOut)
	}

	// 5. run_command with user:
	// - non-SYSTEM worker does NOT advertise run_as_user capability (P1-6), so client gate rejects it cleanly
	if !process.CanRunAsUser() {
		starRes, starErr := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_command",
			Arguments: map[string]any{
				"node":    "mcp-it-worker",
				"command": "echo should-fail-non-system",
				"dir":     workDir,
				"user":    protocol.ActiveUserSession,
			},
		})
		if starErr == nil && (starRes == nil || !starRes.IsError) {
			t.Fatalf("expected non-SYSTEM worker to reject user='*' via capability gate, got: %+v", starRes)
		}
	} else {
		userRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_command",
			Arguments: map[string]any{
				"node":    "mcp-it-worker",
				"command": "echo mcp-user-ok",
				"dir":     workDir,
				"user":    protocol.ActiveUserSession,
			},
		})
		if err != nil || userRes.IsError {
			t.Fatalf("run_command with user='*' failed on LocalSystem worker: %+v err=%v", userRes, err)
		}
		var userOut RunCommandOutput
		bUser, _ := json.Marshal(userRes.StructuredContent)
		_ = json.Unmarshal(bUser, &userOut)
		if userOut.ExitCode != 0 || !strings.Contains(userOut.Output, "mcp-user-ok") || userOut.User == "" {
			t.Fatalf("unexpected run_command(user) output: %+v", userOut)
		}
	}

	// 6. run_command with whitespace-only user must fail explicitly
	wsRes, wsErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_command",
		Arguments: map[string]any{
			"node":    "mcp-it-worker",
			"command": "echo should-not-run",
			"dir":     workDir,
			"user":    "   ",
		},
	})
	if wsErr == nil && (wsRes == nil || !wsRes.IsError) {
		t.Fatalf("expected whitespace-only user to fail, got: %+v", wsRes)
	}
}

func TestServerToolMetadataAndAnnotations(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	dataDir := t.TempDir()
	srv, err := NewServer(ServerOptions{
		DataDir: dataDir,
		Bind:    "127.0.0.1:0",
		Backend: &mockBackend{knownNodes: map[string]protocol.KnownNode{}},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.mcpServer.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect failed: %v", err)
	}
	defer ss.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "meta-test", Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect failed: %v", err)
	}
	defer cs.Close()

	initRes := cs.InitializeResult()
	if initRes == nil || !strings.Contains(initRes.Instructions, "NATIVE PHYSICAL HOSTS") || !strings.Contains(initRes.Instructions, "NO container, VM, or sandbox") {
		t.Fatalf("expected physical host warning in Instructions, got: %+v", initRes)
	}

	toolsRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(toolsRes.Tools) != 7 {
		t.Fatalf("expected 7 tools, got %d", len(toolsRes.Tools))
	}

	wantReadOnly := map[string]bool{
		"list_nodes":   true,
		"list_jobs":    true,
		"get_job_logs": true,
		"list_dir":     true,
		"read_file":    true,
		"run_command":  false,
		"kill_job":     false,
	}
	for _, tool := range toolsRes.Tools {
		expectedRO, ok := wantReadOnly[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		if tool.Annotations == nil {
			t.Fatalf("tool %q missing Annotations", tool.Name)
		}
		if tool.Annotations.ReadOnlyHint != expectedRO {
			t.Fatalf("tool %q ReadOnlyHint=%v, want %v", tool.Name, tool.Annotations.ReadOnlyHint, expectedRO)
		}
		if !expectedRO {
			if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatalf("write tool %q must set DestructiveHint=true", tool.Name)
			}
			if !strings.Contains(tool.Description, "native physical") || !strings.Contains(tool.Description, "irreversible") {
				t.Fatalf("write tool %q description missing physical host/irreversible warning: %q", tool.Name, tool.Description)
			}
		}
		if tool.Name == "run_command" {
			if tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatalf("run_command must set OpenWorldHint=true")
			}
			if !strings.Contains(tool.Description, "System32") || !strings.Contains(tool.Description, "NO sandbox") {
				t.Fatalf("run_command description missing sandbox/System32 context: %q", tool.Description)
			}
			schemaBytes, _ := json.Marshal(tool.InputSchema)
			schemaStr := string(schemaBytes)
			for _, needle := range []string{"ErrorActionPreference", "non-elevated", "D:/dir", "/d/dir"} {
				if !strings.Contains(schemaStr, needle) {
					t.Fatalf("run_command input schema missing %q: %s", needle, schemaStr)
				}
			}
		}
		if tool.Name == "list_dir" && !strings.Contains(tool.Description, "1000 entries") {
			t.Fatalf("list_dir description missing 1000-entry cap: %q", tool.Description)
		}
		if tool.Name == "read_file" && !strings.Contains(tool.Description, "last 64KB") {
			t.Fatalf("read_file description missing last-64KB note: %q", tool.Description)
		}
		if tool.Name == "get_job_logs" || tool.Name == "kill_job" {
			schemaBytes, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(schemaBytes), "omit for local node") {
				t.Fatalf("%s input schema missing local-node fallback note: %s", tool.Name, string(schemaBytes))
			}
		}
	}
}
