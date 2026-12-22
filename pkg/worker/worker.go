package worker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cworker/pkg/fsengine"
	"cworker/pkg/logstream"
	"cworker/pkg/pathutil"
	"cworker/pkg/process"
	"cworker/pkg/protocol"
	"nhooyr.io/websocket"
)

// Config 封装 Worker 启动配置
type Config struct {
	Name     string
	BindAddr string // 监听绑定地址，默认为 "0.0.0.0"；单测或仅本机时可设为 "127.0.0.1" 避免触发防火墙
	Port     int
	DataDir  string
	Token    string
}

// Worker 节点运行时结构
type Worker struct {
	cfg        Config
	mu         sync.RWMutex
	jobs       map[string]*process.ManagedJob
	server     *http.Server
	listenAddr string
	lock       *process.SingleInstanceLock
}

// watchdogGracePeriod 前台同步瞬时任务初始看门狗连接宽限期 (超时未接入视作客户端阵亡自动熔断)
var watchdogGracePeriod = 15 * time.Second

// GenerateToken 使用 Ed25519 随机种子派生高强度不可预测的 64 位十六进制安全 Token
func GenerateToken() (string, error) {
	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate ed25519 token failed: %w", err)
	}
	return hex.EncodeToString(privKey.Seed()), nil
}

// LoadOrCreateToken 读取现有 Token，若不存在则自动生成并以 0600 安全权限落盘
func LoadOrCreateToken(dataDir string) (string, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return "", fmt.Errorf("create data dir failed: %w", err)
	}
	tokenPath := filepath.Join(dataDir, protocol.TokenFileName)
	if content, err := os.ReadFile(tokenPath); err == nil {
		token := strings.TrimSpace(string(content))
		if token != "" {
			return token, nil
		}
	}

	token, err := GenerateToken()
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		return "", fmt.Errorf("save token file failed: %w", err)
	}
	slog.Info("generated ed25519 security token", "path", tokenPath)
	return token, nil
}

// RefreshToken 强制轮换生成新 Token 并以 0600 安全权限覆盖落盘
func RefreshToken(dataDir string) (string, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return "", fmt.Errorf("create data dir failed: %w", err)
	}
	token, err := GenerateToken()
	if err != nil {
		return "", err
	}
	tokenPath := filepath.Join(dataDir, protocol.TokenFileName)
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		return "", fmt.Errorf("save refreshed token failed: %w", err)
	}
	slog.Info("refreshed ed25519 security token", "path", tokenPath)
	return token, nil
}

// NewWorker 初始化 Worker 节点
func NewWorker(cfg Config) (*Worker, error) {
	if cfg.Name == "" {
		hostname, err := os.Hostname()
		if err != nil {
			hostname = "worker-node"
		}
		cfg.Name = hostname
	}

	if cfg.Port == 0 {
		cfg.Port = protocol.DefaultPort
	}

	if cfg.DataDir == "" {
		cfg.DataDir = protocol.DefaultDataDir()
	}

	if cfg.Token == "" {
		token, err := LoadOrCreateToken(cfg.DataDir)
		if err != nil {
			return nil, err
		}
		cfg.Token = token
	}

	w := &Worker{
		cfg:  cfg,
		jobs: make(map[string]*process.ManagedJob),
	}
	w.hydrateJobsFromDisk()
	return w, nil
}

// hydrateJobsFromDisk 从本地磁盘 ~/.cworker/jobs 扫描历史任务，执行冷启动加载与异常中断自愈
func (w *Worker) hydrateJobsFromDisk() {
	jobsDir := filepath.Join(w.cfg.DataDir, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		jobID := entry.Name()
		if !isValidJobID(jobID) {
			continue
		}
		jobDir := filepath.Join(jobsDir, jobID)

		info, err := process.LoadJobMeta(jobDir)
		if err == nil && info != nil {
			// 掉电/异常关机自愈：若原记录为 RUNNING，但 Worker 重启了，说明旧进程已被 Win32 Job Object 内核斩杀
			if info.Status == protocol.JobStatusRunning {
				info.Status = protocol.JobStatusStopped
				info.ExitCode = -1
				now := time.Now()
				info.EndTime = &now
				_ = process.SaveJobMeta(jobDir, *info)
			}
			w.jobs[jobID] = process.NewHistoricJob(*info, jobDir)
		} else {
			// 若 job.json 不存在但存在 output.log (兼容旧版本遗留数据)
			logPath := filepath.Join(jobDir, "output.log")
			if stat, err := os.Stat(logPath); err == nil && !stat.IsDir() {
				modTime := stat.ModTime()
				syntheticInfo := protocol.JobInfo{
					ID:        jobID,
					Name:      jobID,
					Node:      w.cfg.Name,
					Command:   "unknown",
					Status:    protocol.JobStatusStopped,
					StartTime: modTime,
					EndTime:   &modTime,
					ExitCode:  -1,
				}
				_ = process.SaveJobMeta(jobDir, syntheticInfo)
				w.jobs[jobID] = process.NewHistoricJob(syntheticInfo, jobDir)
			}
		}
	}
}

func (w *Worker) Token() string { return w.cfg.Token }
func (w *Worker) Name() string  { return w.cfg.Name }
func (w *Worker) Port() int     { return w.cfg.Port }

// Start 启动 Worker 服务与单例互斥锁
func (w *Worker) Start(ctx context.Context) error {
	// 1. Win32 命名互斥体单例互斥检查 (严防多开争抢端口)
	lockName := fmt.Sprintf("cworker_instance_port_%d", w.cfg.Port)
	lock, err := process.AcquireInstanceLock(lockName)
	if err != nil {
		return fmt.Errorf("[FATAL] another cworker instance is already running on port %d: %w", w.cfg.Port, err)
	}
	w.lock = lock
	defer w.lock.Release()

	// 2. 路由正交化注册 (五件套独立职责端点)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", w.authMiddleware(w.handleHealth))
	mux.HandleFunc("/api/v1/jobs/run", w.authMiddleware(w.handleRunJob))
	mux.HandleFunc("/api/v1/jobs/kill", w.authMiddleware(w.handleKillJob))
	mux.HandleFunc("/api/v1/jobs/ps", w.authMiddleware(w.handleListJobs))
	mux.HandleFunc("/api/v1/jobs/clean", w.authMiddleware(w.handleCleanJobs))
	mux.HandleFunc("/api/v1/jobs/logs", w.authMiddleware(w.handleGetLogs))
	mux.HandleFunc("/api/v1/jobs/stream", w.authMiddleware(w.handleStreamLogs))

	// 文件七件套正交端点
	mux.HandleFunc("/api/v1/fs/roots", w.authMiddleware(w.handleFsRoots))
	mux.HandleFunc("/api/v1/fs/upload", w.authMiddleware(w.handleFsUpload))
	mux.HandleFunc("/api/v1/fs/download", w.authMiddleware(w.handleFsDownload))
	mux.HandleFunc("/api/v1/fs/cat", w.authMiddleware(w.handleFsCat))
	mux.HandleFunc("/api/v1/fs/ls", w.authMiddleware(w.handleFsList))
	mux.HandleFunc("/api/v1/fs/md", w.authMiddleware(w.handleFsMakeDir))
	mux.HandleFunc("/api/v1/fs/rm", w.authMiddleware(w.handleFsRemove))
	mux.HandleFunc("/api/v1/fs/hash", w.authMiddleware(w.handleFsHash))

	bindAddr := w.cfg.BindAddr
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("%s:%d", bindAddr, w.cfg.Port))
	if err != nil {
		return fmt.Errorf("worker listen failed: %w", err)
	}
	w.listenAddr = listener.Addr().String()

	tcpAddr := listener.Addr().(*net.TCPAddr)
	w.cfg.Port = tcpAddr.Port

	w.server = &http.Server{Handler: mux}

	go func() {
		if err := w.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			slog.Error("worker http server error", "err", err)
		}
	}()

	slog.Info("worker service listening",
		"name", w.cfg.Name,
		"port", w.cfg.Port,
		"listen", w.listenAddr,
		"token_configured", w.cfg.Token != "",
	)

	<-ctx.Done()
	w.StopAllJobs(5 * time.Second)
	return w.server.Shutdown(context.Background())
}

// StopAllJobs 终结当前 Worker 管辖的所有活跃任务并释放系统句柄与文件锁
func (w *Worker) StopAllJobs(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	w.mu.RLock()
	jobs := make([]*process.ManagedJob, 0, len(w.jobs))
	for _, j := range w.jobs {
		jobs = append(jobs, j)
	}
	w.mu.RUnlock()

	for _, j := range jobs {
		if j.IsLive() {
			_ = j.Kill()
		}
	}

	for _, j := range jobs {
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}
		_ = j.WaitExit(remain)
	}
}

// WaitAllJobs 等待 Worker 管辖的所有后台任务彻底终结并释放操作系统文件锁
func (w *Worker) WaitAllJobs(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	w.mu.RLock()
	jobs := make([]*process.ManagedJob, 0, len(w.jobs))
	for _, j := range w.jobs {
		jobs = append(jobs, j)
	}
	w.mu.RUnlock()

	for _, j := range jobs {
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}
		_ = j.WaitExit(remain)
	}
}

// 统一鉴权中间件 (采用常数时间比较防御侧信道时序攻击)
func (w *Worker) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if w.cfg.Token != "" {
			authHeader := r.Header.Get("Authorization")
			expected := "Bearer " + w.cfg.Token
			queryToken := r.URL.Query().Get("token")

			matchHeader := subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) == 1
			matchQuery := subtle.ConstantTimeCompare([]byte(queryToken), []byte(w.cfg.Token)) == 1

			if !matchHeader && !matchQuery {
				http.Error(rw, "unauthorized: invalid or missing bearer token", http.StatusUnauthorized)
				return
			}
		}
		next(rw, r)
	}
}

func (w *Worker) handleHealth(rw http.ResponseWriter, r *http.Request) {
	nodeInfo := w.collectNodeInfo()
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(nodeInfo)
}

func (w *Worker) collectNodeInfo() protocol.NodeInfo {
	w.mu.RLock()
	activeCount := 0
	for _, j := range w.jobs {
		if j.GetInfo().Status == protocol.JobStatusRunning {
			activeCount++
		}
	}
	w.mu.RUnlock()

	freeMB, totalMB, _ := process.GetSystemMemory()
	cpuPercent := process.GetSystemCPUPercent()

	var capabilities []string
	if process.CanRunAsUser() {
		capabilities = []string{protocol.CapabilityRunAsUser}
	}

	return protocol.NodeInfo{
		Name:         w.cfg.Name,
		Status:       protocol.NodeStatusOnline,
		Version:      protocol.Version,
		OSVersion:    process.GetWindowsOSVersion(),
		Capabilities: capabilities,
		Metrics: protocol.NodeMetrics{
			CPUPercent: cpuPercent,
			CPUCores:   runtime.NumCPU(),
			MemFreeMB:  freeMB,
			MemTotalMB: totalMB,
		},
		ActiveJobs: activeCount,
		LastSeen:   time.Now(),
	}
}

// HTTP 任务相关处理器

func (w *Worker) handleRunJob(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req protocol.RunJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(rw, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	b := make([]byte, 4)
	_, _ = rand.Read(b)
	jobID := "job-" + hex.EncodeToString(b)

	job, err := process.StartJob(req, jobID, w.cfg.Name, w.cfg.DataDir)
	if err != nil {
		http.Error(rw, "start job failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.mu.Lock()
	w.jobs[jobID] = job
	w.mu.Unlock()

	// 若任务声明了 KillOnDisconnect，启动看门狗连接宽限期定时器 (防客户端在建立 WebSocket 连接前即意外阵亡残留孤儿)
	if req.KillOnDisconnect {
		time.AfterFunc(watchdogGracePeriod, func() {
			w.mu.RLock()
			j, exists := w.jobs[jobID]
			w.mu.RUnlock()
			if exists && j.GetInfo().Status == protocol.JobStatusRunning && !j.HasWatchdogConnected() {
				slog.Warn("watchdog never connected to ephemeral job within 15s grace period, auto-killing", "job_id", jobID)
				_ = j.Kill()
				if j.CleanOnDisconnect() {
					w.mu.Lock()
					delete(w.jobs, jobID)
					w.mu.Unlock()
					go func() {
						_ = j.WaitExit(3 * time.Second)
						_ = os.RemoveAll(filepath.Join(w.cfg.DataDir, "jobs", jobID))
					}()
				}
			}
		})
	}

	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(job.GetInfo())
}

func (w *Worker) handleKillJob(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req protocol.KillJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(rw, "bad request", http.StatusBadRequest)
		return
	}

	w.mu.RLock()
	job, exists := w.jobs[req.JobID]
	w.mu.RUnlock()

	if !exists {
		http.Error(rw, "job not found", http.StatusNotFound)
		return
	}

	_ = job.Kill()
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(job.GetInfo())
}

func (w *Worker) handleListJobs(rw http.ResponseWriter, r *http.Request) {
	w.mu.RLock()
	defer w.mu.RUnlock()

	list := make([]protocol.JobInfo, 0, len(w.jobs))
	for _, j := range w.jobs {
		list = append(list, j.GetInfo())
	}

	// 权威时序下沉 (SSOT)：RUNNING 优先置顶，其余任务按启动时间 StartTime 倒序
	sort.SliceStable(list, func(i, j int) bool {
		iRunning := list[i].Status == protocol.JobStatusRunning
		jRunning := list[j].Status == protocol.JobStatusRunning
		if iRunning && !jRunning {
			return true
		}
		if !iRunning && jRunning {
			return false
		}
		return list[i].StartTime.After(list[j].StartTime)
	})

	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(list)
}

func (w *Worker) handleCleanJobs(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req protocol.CleanJobsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(rw, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.JobID == "" && !req.All && req.Days <= 0 {
		http.Error(rw, "bad request: must specify job_id, all, or days > 0", http.StatusBadRequest)
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	// 1. 若指定了 JobID，精准定向单任务清理 (RUNNING 状态严格受保护)
	if req.JobID != "" {
		if !isValidJobID(req.JobID) {
			http.Error(rw, "invalid job_id", http.StatusBadRequest)
			return
		}

		job, exists := w.jobs[req.JobID]
		if exists && job.GetInfo().Status == protocol.JobStatusRunning {
			http.Error(rw, fmt.Sprintf("cannot clean running job '%s'", req.JobID), http.StatusConflict)
			return
		}

		jobDir := filepath.Join(w.cfg.DataDir, "jobs", req.JobID)
		dirExists := false
		if fi, err := os.Stat(jobDir); err == nil && fi.IsDir() {
			dirExists = true
		}

		if !exists && !dirExists {
			http.Error(rw, fmt.Sprintf("job '%s' not found", req.JobID), http.StatusNotFound)
			return
		}

		freedBytes := getDirSize(jobDir)
		_ = os.RemoveAll(jobDir)
		delete(w.jobs, req.JobID)

		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(protocol.CleanJobsResponse{
			CleanedCount: 1,
			FreedBytes:   freedBytes,
		})
		return
	}

	cleanedCount := 0
	var freedBytes int64
	cleanedDirs := make(map[string]bool)

	now := time.Now()
	// 1. 遍历内存中登记的任务
	for jobID, job := range w.jobs {
		info := job.GetInfo()
		// 严禁清理正在运行中的活跃任务
		if info.Status == protocol.JobStatusRunning {
			continue
		}

		shouldClean := false
		if req.All {
			shouldClean = true
		} else if req.Days > 0 {
			checkTime := info.StartTime
			if info.EndTime != nil {
				checkTime = *info.EndTime
			}
			if now.Sub(checkTime) >= time.Duration(req.Days)*24*time.Hour {
				shouldClean = true
			}
		}

		if shouldClean {
			delete(w.jobs, jobID)
			cleanedCount++

			jobDir := filepath.Join(w.cfg.DataDir, "jobs", jobID)
			freedBytes += getDirSize(jobDir)
			_ = os.RemoveAll(jobDir)
			cleanedDirs[jobID] = true
		}
	}

	// 2. 扫描磁盘上的孤儿目录 (彻底清除未在内存中但符合清理条件的磁盘残余)
	jobsDir := filepath.Join(w.cfg.DataDir, "jobs")
	if entries, err := os.ReadDir(jobsDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			jobID := entry.Name()
			if cleanedDirs[jobID] {
				continue
			}
			// 如果内存中仍处于活跃 RUNNING 状态，严格保护绝不清理
			if j, exists := w.jobs[jobID]; exists && j.GetInfo().Status == protocol.JobStatusRunning {
				continue
			}

			jobDir := filepath.Join(jobsDir, jobID)
			shouldClean := false
			if req.All {
				shouldClean = true
			} else if req.Days > 0 {
				if fi, err := entry.Info(); err == nil {
					if now.Sub(fi.ModTime()) >= time.Duration(req.Days)*24*time.Hour {
						shouldClean = true
					}
				}
			}

			if shouldClean {
				delete(w.jobs, jobID)
				cleanedCount++
				freedBytes += getDirSize(jobDir)
				_ = os.RemoveAll(jobDir)
			}
		}
	}

	resp := protocol.CleanJobsResponse{
		CleanedCount: cleanedCount,
		FreedBytes:   freedBytes,
	}

	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(resp)
}

// getDirSize 统计指定目录下的所有文件总大小 (字节)
func getDirSize(path string) int64 {
	var size int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size
}

// isValidJobID 校验任务 ID 是否合法，阻断路径遍历与特殊字符注入
func isValidJobID(jobID string) bool {
	if jobID == "" || len(jobID) > 128 {
		return false
	}
	for _, ch := range jobID {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// tailFile 高性能读取文件末尾指定行数，内存严格有界，杜绝超大日志引发 OOM
func tailFile(file *os.File, n int) ([]byte, error) {
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := stat.Size()
	if size == 0 {
		return []byte{}, nil
	}

	if size <= 64*1024 {
		content, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}
		return extractLastNLines(content, n), nil
	}

	chunkSize := int64(64 * 1024)
	offset := size
	var tailData []byte
	newlines := 0

	for offset > 0 {
		readSize := chunkSize
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize

		buf := make([]byte, readSize)
		if _, err := file.ReadAt(buf, offset); err != nil && err != io.EOF {
			return nil, err
		}

		tailData = append(buf, tailData...)
		newlines += bytes.Count(buf, []byte("\n"))
		if newlines >= n+1 || len(tailData) >= 2*1024*1024 {
			break
		}
	}

	return extractLastNLines(tailData, n), nil
}

func extractLastNLines(content []byte, n int) []byte {
	text := string(content)
	hasTrailingNewline := strings.HasSuffix(text, "\n")
	if hasTrailingNewline {
		text = strings.TrimSuffix(text, "\n")
		text = strings.TrimSuffix(text, "\r")
	}
	allLines := strings.Split(text, "\n")
	if len(allLines) > n {
		allLines = allLines[len(allLines)-n:]
	}
	result := strings.Join(allLines, "\n")
	if hasTrailingNewline {
		result += "\n"
	}
	return []byte(result)
}

type utf8Writer struct {
	w io.Writer
}

func (u *utf8Writer) Write(p []byte) (int, error) {
	clean := logstream.EnsureUTF8(p)
	_, err := u.w.Write(clean)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func parseTextSliceOptions(r *http.Request) protocol.TextSliceOptions {
	q := r.URL.Query()
	opts := protocol.TextSliceOptions{
		LineRange: q.Get("range"),
		All:       q.Get("all") == "true",
	}
	if linesStr := q.Get("lines"); linesStr != "" {
		if n, err := strconv.Atoi(linesStr); err == nil && n > 0 {
			opts.Tail = n
		}
	}
	if tailStr := q.Get("tail"); tailStr != "" {
		if n, err := strconv.Atoi(tailStr); err == nil && n > 0 {
			opts.Tail = n
		}
	}
	if headStr := q.Get("head"); headStr != "" {
		if n, err := strconv.Atoi(headStr); err == nil && n > 0 {
			opts.Head = n
		}
	}
	return opts
}

func (w *Worker) handleGetLogs(rw http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Query().Get("job_id")
	if !isValidJobID(jobID) {
		http.Error(rw, "invalid or missing job_id", http.StatusBadRequest)
		return
	}

	logPath := filepath.Join(w.cfg.DataDir, "jobs", jobID, "output.log")
	file, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "log not found", http.StatusNotFound)
			return
		}
		http.Error(rw, "read log failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer file.Close()

	opts := parseTextSliceOptions(r)

	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer := &utf8Writer{w: rw}
	truncated, err := fsengine.SliceFile(file, opts, writer)
	if err != nil {
		http.Error(rw, "slice log failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if truncated {
		rw.Header().Set("X-Content-Truncated", "true")
		fi, _ := file.Stat()
		sizeMB := float64(fi.Size()) / (1024 * 1024)
		_, _ = fmt.Fprintf(rw, "\n[NOTICE] Log size (%.2f MB) exceeds 1 MB limit. Truncated to last 100 lines. Use -n, --head, -L, or --all to override.\n", sizeMB)
	}
}

func (w *Worker) handleFsCat(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	file, err := os.Open(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "file not found", http.StatusNotFound)
			return
		}
		http.Error(rw, "open file failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer file.Close()

	fi, err := file.Stat()
	if err != nil {
		http.Error(rw, "stat file failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if fi.IsDir() {
		http.Error(rw, "path is a directory, not a file", http.StatusBadRequest)
		return
	}

	opts := parseTextSliceOptions(r)

	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer := &utf8Writer{w: rw}
	truncated, err := fsengine.SliceFile(file, opts, writer)
	if err != nil {
		http.Error(rw, "slice file failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if truncated {
		rw.Header().Set("X-Content-Truncated", "true")
		sizeMB := float64(fi.Size()) / (1024 * 1024)
		_, _ = fmt.Fprintf(rw, "\n[NOTICE] File size (%.2f MB) exceeds 1 MB limit. Truncated to last 100 lines. Use -n, --head, -L, or --all to override.\n", sizeMB)
	}
}

func (w *Worker) handleStreamLogs(rw http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Query().Get("job_id")
	if !isValidJobID(jobID) {
		http.Error(rw, "invalid or missing job_id", http.StatusBadRequest)
		return
	}

	w.mu.RLock()
	job, exists := w.jobs[jobID]
	w.mu.RUnlock()

	logPath := filepath.Join(w.cfg.DataDir, "jobs", jobID, "output.log")

	if !exists {
		// 若内存中无该任务对象 (例如任务执行完毕后 Worker 曾重启)，仍兜底直读磁盘历史日志
		if f, err := os.Open(logPath); err == nil {
			defer f.Close()
			conn, err := websocket.Accept(rw, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err == nil {
				defer conn.Close(websocket.StatusNormalClosure, "")
				data, _ := io.ReadAll(f)
				if len(data) > 0 {
					_ = conn.Write(r.Context(), websocket.MessageText, logstream.EnsureUTF8(data))
				}
			}
			return
		}
		http.Error(rw, "job not found", http.StatusNotFound)
		return
	}

	conn, err := websocket.Accept(rw, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// 1. 先将已落盘历史输出转为安全 UTF-8 推送到客户端
	if f, err := os.Open(logPath); err == nil {
		if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
			var hist []byte
			if fi.Size() > 64*1024 {
				hist, _ = tailFile(f, 200)
			} else {
				hist, _ = io.ReadAll(f)
			}
			if len(hist) > 0 {
				_ = conn.Write(r.Context(), websocket.MessageText, logstream.EnsureUTF8(hist))
			}
		}
		_ = f.Close()
	}

	// 2. 若任务已结束或广播器未就绪 (例如历史任务)，推送完历史日志即可正常关闭
	if job.GetInfo().Status != protocol.JobStatusRunning || job.Broadcaster() == nil {
		return
	}

	subCh, unsubscribe := job.Broadcaster().Subscribe()
	defer unsubscribe()

	// 异步监听客户端连接生命周期 (捕获 Close Frame、TCP 断开与外部硬杀)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		for {
			_, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
		}
	}()

	isWatchdog := r.URL.Query().Get("watchdog") == "1"
	if isWatchdog {
		job.SetWatchdogConnected()
	}

	for {
		select {
		case <-clientDone:
			w.handleEphemeralDisconnect(job, jobID, isWatchdog)
			return
		case <-r.Context().Done():
			w.handleEphemeralDisconnect(job, jobID, isWatchdog)
			return
		case chunk, ok := <-subCh:
			if !ok {
				return
			}
			err := conn.Write(r.Context(), websocket.MessageText, logstream.EnsureUTF8(chunk))
			if err != nil {
				w.handleEphemeralDisconnect(job, jobID, isWatchdog)
				return
			}
		}
	}
}

// handleEphemeralDisconnect 响应瞬时任务客户端异常失联，执行内核级强杀与现场自动清理
func (w *Worker) handleEphemeralDisconnect(job *process.ManagedJob, jobID string, isWatchdog bool) {
	// 严格门禁：只有专属看门狗断开且声明了 KillOnDisconnect 才触发强杀
	// 绝不允许普通的日志查看者 (cw logs -f 或 Web UI) 断开误杀他人任务
	if !isWatchdog || job == nil || !job.KillOnDisconnect() {
		return
	}
	if job.GetInfo().Status == protocol.JobStatusRunning {
		slog.Warn("watchdog disconnected on ephemeral job, auto-killing process tree", "job_id", jobID)
		_ = job.Kill()
		if job.CleanOnDisconnect() {
			// 立即从内存账本移出，保证 cw ps / API 查询毫秒级清空
			w.mu.Lock()
			delete(w.jobs, jobID)
			w.mu.Unlock()

			// 异步解耦物理清理：绝不阻塞当前 HTTP 请求协程，交由独立协程等待进程退出并擦除目录
			go func() {
				_ = job.WaitExit(3 * time.Second)
				_ = os.RemoveAll(filepath.Join(w.cfg.DataDir, "jobs", jobID))
			}()
		}
	}
}

// 远端文件七件套正交独立处理器

func (w *Worker) handleFsRoots(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	roots := pathutil.GetAvailableDrives()
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(roots)
}

func (w *Worker) handleFsUpload(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	expectedHash := strings.TrimSpace(r.Header.Get("X-File-SHA256"))
	computedHash, err := fsengine.SaveStreamWithContext(r.Context(), cleanPath, r.Body, expectedHash)
	if err != nil {
		if errors.Is(err, fsengine.ErrDestinationIsDir) || errors.Is(err, fsengine.ErrHashMismatch) {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(rw, "write file failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	rw.Header().Set("X-File-SHA256", computedHash)
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("OK"))
}

func (w *Worker) handleFsDownload(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	f, err := os.Open(cleanPath)
	if err != nil {
		http.Error(rw, "open file failed: "+err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		http.Error(rw, "stat file failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if fi.IsDir() {
		http.Error(rw, "path is a directory, use recursive copy (-r)", http.StatusBadRequest)
		return
	}

	// 提前发送文件大小供客户端进度条初始化，保留 chunked transfer 与 trailer 校验
	rw.Header().Set("X-File-Size", fmt.Sprintf("%d", fi.Size()))
	rw.Header().Set("Trailer", "X-File-SHA256")
	rw.Header().Set("Content-Type", "application/octet-stream")

	hasher := sha256.New()
	mw := io.MultiWriter(rw, hasher)
	if _, err := io.Copy(mw, f); err != nil {
		return
	}

	fileHash := hex.EncodeToString(hasher.Sum(nil))
	rw.Header().Set("X-File-SHA256", fileHash)
}

func (w *Worker) handleFsList(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	recursive := r.URL.Query().Get("recursive") == "true"
	list, err := fsengine.ListDir(cleanPath, recursive)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "path not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, fsengine.ErrPathIsFile) {
			http.Error(rw, "path is a file, not a directory", http.StatusBadRequest)
			return
		}
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}

	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(list)
}

func (w *Worker) handleFsMakeDir(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := fsengine.MakeDir(cleanPath); err != nil {
		http.Error(rw, "mkdir failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("CREATED"))
}

func (w *Worker) handleFsRemove(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	recursive := r.URL.Query().Get("recursive") == "true"
	isStream := r.URL.Query().Get("stream") == "true" || strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")

	// 快速预检错误 (路径不存在或非空目录未加 -r)，避免写入 200 Header 后才报错
	fi, err := os.Lstat(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "path not found", http.StatusNotFound)
			return
		}
		http.Error(rw, "stat failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if fi.IsDir() && !recursive {
		f, err := os.Open(cleanPath)
		if err == nil {
			entries, _ := f.ReadDir(1)
			_ = f.Close()
			if len(entries) > 0 {
				http.Error(rw, "path is a non-empty directory, requires recursive flag (-r)", http.StatusBadRequest)
				return
			}
		}
	}

	if isStream {
		rw.Header().Set("Content-Type", "application/x-ndjson")
		rw.WriteHeader(http.StatusOK)
		flusher, hasFlusher := rw.(http.Flusher)
		if hasFlusher {
			flusher.Flush()
		}

		enc := json.NewEncoder(rw)
		finalCount, err := fsengine.RemoveWithProgress(r.Context(), cleanPath, recursive, func(count int64) {
			if r.Context().Err() != nil {
				return
			}
			_ = enc.Encode(protocol.FsRmEvent{
				Event:        protocol.FsRmEventProgress,
				RemovedCount: count,
			})
			if hasFlusher {
				flusher.Flush()
			}
		})

		if err != nil {
			_ = enc.Encode(protocol.FsRmEvent{
				Event: protocol.FsRmEventError,
				Error: err.Error(),
			})
			if hasFlusher {
				flusher.Flush()
			}
			return
		}

		_ = enc.Encode(protocol.FsRmEvent{
			Event:        protocol.FsRmEventDone,
			RemovedCount: finalCount,
		})
		if hasFlusher {
			flusher.Flush()
		}
		return
	}

	// 传统非流式模式 (向后兼容)
	if err := fsengine.Remove(cleanPath, recursive); err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "path not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, fsengine.ErrNonEmptyDirRequiresRecursive) {
			http.Error(rw, "path is a non-empty directory, requires recursive flag (-r)", http.StatusBadRequest)
			return
		}
		http.Error(rw, "remove failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("DELETED"))
}

func (w *Worker) handleFsHash(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawPath := r.URL.Query().Get("path")
	cleanPath, err := pathutil.NormalizeLocalPath(rawPath)
	if err != nil {
		http.Error(rw, "invalid path: "+err.Error(), http.StatusBadRequest)
		return
	}

	recursive := r.URL.Query().Get("recursive") == "true"

	fi, err := os.Stat(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(rw, "path not found", http.StatusNotFound)
			return
		}
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}

	if fi.IsDir() && !recursive {
		http.Error(rw, "path is a directory, requires recursive flag (-r)", http.StatusBadRequest)
		return
	}

	isStream := r.URL.Query().Get("stream") == "true" || strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")

	if isStream {
		rw.Header().Set("Content-Type", "application/x-ndjson")
		rw.WriteHeader(http.StatusOK)
		flusher, hasFlusher := rw.(http.Flusher)
		if hasFlusher {
			flusher.Flush()
		}

		enc := json.NewEncoder(rw)
		lastFlush := time.Now()
		_, err = fsengine.HashStream(cleanPath, recursive, func(ev protocol.FsHashEvent) error {
			if ctxErr := r.Context().Err(); ctxErr != nil {
				return ctxErr
			}
			if encErr := enc.Encode(ev); encErr != nil {
				return encErr
			}
			if hasFlusher {
				now := time.Now()
				// 节流推送策略：
				// 1. 任务初始化 (Init) 与完成 (Done) 立即推，保证首尾毫秒级响应；
				// 2. 大文件分块进度 (Progress) 立即推，保证连接看门狗与实时心跳；
				// 3. 密集小文件条目 (Entry) 按 100ms 时间窗口合并 Flush，消除高频碎包对网络的严重占用。
				if ev.Event == protocol.FsHashEventInit ||
					ev.Event == protocol.FsHashEventDone ||
					ev.Event == protocol.FsHashEventProgress ||
					now.Sub(lastFlush) >= 100*time.Millisecond {
					flusher.Flush()
					lastFlush = now
				}
			}
			return nil
		})
		if hasFlusher {
			flusher.Flush()
		}
		if err != nil {
			errEv := protocol.FsHashEvent{
				Event: protocol.FsHashEventType("error"),
				Error: err.Error(),
			}
			_ = enc.Encode(errEv)
			if hasFlusher {
				flusher.Flush()
			}
		}
		return
	}

	list, err := fsengine.Hash(cleanPath, recursive)
	if err != nil {
		http.Error(rw, "hash failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(list)
}

