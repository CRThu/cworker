package process

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"cworker/pkg/logstream"
	"cworker/pkg/protocol"
	"golang.org/x/sys/windows"
)

// JobMetaFileName 统一任务元数据持久化文件名 (SSOT)
const JobMetaFileName = "job.json"

// SaveJobMeta 将 JobInfo 原子持久化至指定任务目录下的 job.json
func SaveJobMeta(jobDir string, info protocol.JobInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job meta failed: %w", err)
	}

	tmpFile := filepath.Join(jobDir, JobMetaFileName+".tmp")
	targetFile := filepath.Join(jobDir, JobMetaFileName)

	if err := os.WriteFile(tmpFile, data, 0644); err != nil {
		return fmt.Errorf("write tmp job meta failed: %w", err)
	}

	// 兼容 Windows 下原子重命名替换
	if err := os.Rename(tmpFile, targetFile); err != nil {
		_ = os.Remove(targetFile)
		if err := os.Rename(tmpFile, targetFile); err != nil {
			return fmt.Errorf("rename job meta failed: %w", err)
		}
	}
	return nil
}

// LoadJobMeta 从任务目录读取 job.json
func LoadJobMeta(jobDir string) (*protocol.JobInfo, error) {
	targetFile := filepath.Join(jobDir, JobMetaFileName)
	data, err := os.ReadFile(targetFile)
	if err != nil {
		return nil, err
	}
	var info protocol.JobInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("unmarshal job meta failed: %w", err)
	}
	return &info, nil
}

// ManagedJob 统一维护单个被管任务的全部运行时状态与物理资源句柄
type ManagedJob struct {
	mu                sync.Mutex
	info              protocol.JobInfo
	jobDir            string
	killOnDisconnect  bool
	cleanOnDisconnect bool
	watchdogConnected bool
	cmd               *exec.Cmd
	userProc          *userProcess
	jobObj            *JobObject
	logFile           *os.File
	broadcaster       *logstream.Broadcaster
	done              chan struct{}

	lastCpuMs time.Duration
	lastTime  time.Time
}

// NewHistoricJob 为冷启动恢复的历史任务构建只读托管句柄
func NewHistoricJob(info protocol.JobInfo, jobDir string) *ManagedJob {
	done := make(chan struct{})
	close(done)
	return &ManagedJob{
		info:   info,
		jobDir: jobDir,
		done:   done,
	}
}

// IsLive 检查当前任务是否为活动中/正在被当前 Worker 管辖的物理进程句柄
func (j *ManagedJob) IsLive() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return (j.cmd != nil || j.userProc != nil) && j.jobObj != nil && j.info.Status == protocol.JobStatusRunning
}

// StartJob 在 Worker 本地启动命令，关联 Job Object 并建立多路日志重定向
func StartJob(req protocol.RunJobRequest, jobID string, nodeName string, logRoot string) (*ManagedJob, error) {
	// 1. 先解析执行身份（--user）与外壳路径，避免参数错误时残留空任务目录
	userToken, resolvedUser, err := resolveUserLaunch(req.User)
	if err != nil {
		return nil, err
	}
	defer func() {
		if userToken != 0 {
			_ = userToken.Close()
		}
	}()

	spec, err := resolveShellSpec(req)
	if err != nil {
		return nil, fmt.Errorf("build shell command failed: %w", err)
	}

	// 2. 规范化日志存储目录: ~/.cworker/jobs/<job_id>/output.log
	jobLogDir := filepath.Join(logRoot, "jobs", jobID)
	if err := os.MkdirAll(jobLogDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create job log dir: %w", err)
	}
	logFilePath := filepath.Join(jobLogDir, "output.log")
	logFile, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open output.log: %w", err)
	}

	broadcaster := logstream.NewBroadcaster()
	multiWriter := io.MultiWriter(logFile, broadcaster)

	// 3. 创建专用 Win32 作业对象
	jobName := fmt.Sprintf("cworker-job-%s", jobID)
	jobObj, err := CreateJobObject(jobName)
	if err != nil {
		logFile.Close()
		broadcaster.Close()
		return nil, fmt.Errorf("failed to create job object: %w", err)
	}

	var (
		cmd      *exec.Cmd
		userProc *userProcess
		pid      int
		dir      string
	)
	if userToken != 0 {
		// 4a. 通过 CreateProcessAsUser 以目标已登录用户身份启动（含独立用户环境块与句柄白名单隔离）
		userProc, dir, err = startProcessAsUser(userToken, spec, req.Dir, jobObj, multiWriter)
		if err != nil {
			jobObj.Close()
			logFile.Close()
			broadcaster.Close()
			return nil, fmt.Errorf("failed to start command as user %q: %w", resolvedUser, err)
		}
		pid = userProc.pid
	} else {
		// 4b. 默认路径：继承当前 Worker 进程身份（SYSTEM 或前台调试用户）
		cmd = buildCmdFromSpec(spec)
		if req.Dir != "" {
			cmd.Dir = req.Dir
		}
		cmd.Stdout = multiWriter
		cmd.Stderr = multiWriter

		if err := cmd.Start(); err != nil {
			jobObj.Close()
			logFile.Close()
			broadcaster.Close()
			return nil, fmt.Errorf("failed to start command: %w", err)
		}

		// 将主进程句柄加入 Job Object，由内核自动托管其后续所有子孙进程
		hProcess, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
		if err == nil {
			_ = jobObj.AssignProcess(hProcess)
			_ = windows.CloseHandle(hProcess)
		}
		pid = cmd.Process.Pid
		dir = cmd.Dir
	}

	job := &ManagedJob{
		info: protocol.JobInfo{
			ID:        jobID,
			Name:      req.Name,
			Node:      nodeName,
			Command:   req.Command,
			Dir:       dir,
			User:      resolvedUser,
			Status:    protocol.JobStatusRunning,
			PID:       pid,
			StartTime: time.Now(),
		},
		jobDir:            jobLogDir,
		killOnDisconnect:  req.KillOnDisconnect,
		cleanOnDisconnect: req.CleanOnDisconnect,
		cmd:               cmd,
		userProc:          userProc,
		jobObj:            jobObj,
		logFile:           logFile,
		broadcaster:       broadcaster,
		done:              make(chan struct{}),
		lastTime:          time.Now(),
	}

	// 原子落盘初始元数据 (RUNNING)
	_ = SaveJobMeta(jobLogDir, job.info)

	// 异步监听进程生命周期退出
	go job.waitExit()

	return job, nil
}

func (j *ManagedJob) waitExit() {
	defer close(j.done)

	var (
		exitCode int
		err      error
	)
	if j.userProc != nil {
		exitCode, err = j.userProc.wait()
	} else {
		err = j.cmd.Wait()
	}

	j.mu.Lock()
	now := time.Now()
	j.info.EndTime = &now

	if j.info.Status == protocol.JobStatusRunning {
		if j.userProc != nil {
			if err != nil {
				j.info.ExitCode = -1
				j.info.Status = protocol.JobStatusFailed
			} else {
				j.info.ExitCode = exitCode
				if exitCode != 0 {
					j.info.Status = protocol.JobStatusFailed
				} else {
					j.info.Status = protocol.JobStatusCompleted
				}
			}
		} else if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				j.info.ExitCode = exitErr.ExitCode()
			} else {
				j.info.ExitCode = -1
			}
			j.info.Status = protocol.JobStatusFailed
		} else {
			j.info.ExitCode = 0
			j.info.Status = protocol.JobStatusCompleted
		}
	}

	// 持久化最终退出状态
	if j.jobDir != "" {
		_ = SaveJobMeta(j.jobDir, j.info)
	}
	j.mu.Unlock()

	// 释放资源
	if j.jobObj != nil {
		_ = j.jobObj.Close()
	}
	if j.logFile != nil {
		_ = j.logFile.Close()
	}
	if j.broadcaster != nil {
		j.broadcaster.Close()
	}
}

// WaitExit 等待任务完全退出并安全释放所有底层句柄 (包括进程树、日志文件锁与 Win32 句柄)
func (j *ManagedJob) WaitExit(timeout time.Duration) bool {
	if j == nil || j.done == nil {
		return true
	}
	select {
	case <-j.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Kill 触发 Win32 Job Object 终结，由 Windows 内核一网打尽全部子孙进程
func (j *ManagedJob) Kill() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if (j.cmd == nil && j.userProc == nil) || j.jobObj == nil {
		return errors.New("cannot kill non-live or historical job")
	}

	if j.info.Status != protocol.JobStatusRunning {
		return nil
	}

	j.info.Status = protocol.JobStatusStopped
	now := time.Now()
	j.info.EndTime = &now

	if j.jobDir != "" {
		_ = SaveJobMeta(j.jobDir, j.info)
	}

	if j.jobObj != nil {
		_ = j.jobObj.Terminate(1)
	} else if j.cmd != nil && j.cmd.Process != nil {
		_ = j.cmd.Process.Kill()
	}

	return nil
}

// GetInfo 返回当前最新任务状态与度量指标
func (j *ManagedJob) GetInfo() protocol.JobInfo {
	j.mu.Lock()
	defer j.mu.Unlock()

	info := j.info
	if info.Status == protocol.JobStatusRunning && j.jobObj != nil {
		cpuMs, memMB, _, err := j.jobObj.QueryMetrics()
		if err == nil {
			info.Metrics.MemoryMB = memMB
			// 粗略计算 CPU 百分比
			now := time.Now()
			elapsed := now.Sub(j.lastTime)
			if elapsed > 0 {
				deltaCpu := time.Duration(cpuMs)*time.Millisecond - j.lastCpuMs
				percent := float64(deltaCpu) / float64(elapsed) * 100
				if percent < 0 {
					percent = 0
				}
				info.Metrics.CPUPercent = percent
			}
			j.lastCpuMs = time.Duration(cpuMs) * time.Millisecond
			j.lastTime = now
		}
	}

	return info
}

// Broadcaster 返回日志广播器，供 WebSocket 连接实时订阅输出
func (j *ManagedJob) Broadcaster() *logstream.Broadcaster {
	return j.broadcaster
}

// KillOnDisconnect 返回是否在客户端异常断开时联动终止任务
func (j *ManagedJob) KillOnDisconnect() bool {
	if j == nil {
		return false
	}
	return j.killOnDisconnect
}

// CleanOnDisconnect 返回是否在客户端异常断开时自动清理现场
func (j *ManagedJob) CleanOnDisconnect() bool {
	if j == nil {
		return false
	}
	return j.cleanOnDisconnect
}

// SetWatchdogConnected 标记专属看门狗连接已建立就绪
func (j *ManagedJob) SetWatchdogConnected() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.watchdogConnected = true
}

// HasWatchdogConnected 检查是否曾成功建立专属看门狗连接
func (j *ManagedJob) HasWatchdogConnected() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.watchdogConnected
}

// shellSpec 封装统一的外壳可执行文件与命令行参数契约 (SSOT)
type shellSpec struct {
	shell   string
	appPath string
	args    []string // 不含 argv[0]
	cmdLine string   // 完整 Windows 命令行（用于 cmd.exe 原样直传或 CreateProcessAsUser）
	rawCmd  bool     // cmd.exe 专有：保留 req.Command 原样双引号包裹
}

func resolveShellSpec(req protocol.RunJobRequest) (shellSpec, error) {
	shell := strings.ToLower(strings.TrimSpace(req.Shell))
	if shell == "" {
		shell = "cmd"
	}

	switch shell {
	case "cmd":
		var appPath string
		if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
			candidate := filepath.Join(sysRoot, "System32", "cmd.exe")
			if _, statErr := os.Stat(candidate); statErr == nil {
				appPath = candidate
			}
		}
		if appPath == "" {
			looked, lookErr := exec.LookPath("cmd.exe")
			if lookErr != nil {
				return shellSpec{}, fmt.Errorf("built-in shell 'cmd.exe' not found: %w", lookErr)
			}
			appPath = looked
		}
		if !filepath.IsAbs(appPath) {
			return shellSpec{}, fmt.Errorf("resolved cmd.exe path %q is not absolute", appPath)
		}
		return shellSpec{
			shell:   "cmd",
			appPath: appPath,
			cmdLine: fmt.Sprintf(`cmd.exe /c "%s"`, req.Command),
			rawCmd:  true,
		}, nil

	case "pwsh":
		appPath, err := exec.LookPath("pwsh")
		if err != nil {
			return shellSpec{}, fmt.Errorf("specified shell 'pwsh' not found in system PATH (please install PowerShell 7+ or use '--shell powershell' for Windows built-in PowerShell)")
		}
		if !filepath.IsAbs(appPath) {
			return shellSpec{}, fmt.Errorf("resolved pwsh path %q is not absolute", appPath)
		}
		// 使用 try-catch 保护 Console 编码与管道输出编码，防御无 Console (如 Windows 服务 Session 0) 环境下的 IOException
		wrapped := fmt.Sprintf(`$ErrorActionPreference = 'Stop'; try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8; $OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}; %s; if ($LASTEXITCODE) { exit $LASTEXITCODE }`, req.Command)
		args := []string{"-NoProfile", "-NonInteractive", "-Command", wrapped}
		return shellSpec{
			shell:   "pwsh",
			appPath: appPath,
			args:    args,
			cmdLine: buildCommandLine(append([]string{appPath}, args...)),
		}, nil

	case "powershell":
		var appPath string
		if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
			candidate := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
			if _, statErr := os.Stat(candidate); statErr == nil {
				appPath = candidate
			}
		}
		if appPath == "" {
			looked, lookErr := exec.LookPath("powershell")
			if lookErr != nil {
				return shellSpec{}, fmt.Errorf("built-in shell 'powershell' not found in system PATH: %w", lookErr)
			}
			appPath = looked
		}
		if !filepath.IsAbs(appPath) {
			return shellSpec{}, fmt.Errorf("resolved powershell path %q is not absolute", appPath)
		}
		// 使用 try-catch 保护 Console 编码与管道输出编码，防御无 Console (如 Windows 服务 Session 0) 环境下的 IOException
		wrapped := fmt.Sprintf(`$ErrorActionPreference = 'Stop'; try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8; $OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}; %s; if ($LASTEXITCODE) { exit $LASTEXITCODE }`, req.Command)
		args := []string{"-ExecutionPolicy", "Bypass", "-NoProfile", "-NonInteractive", "-Command", wrapped}
		return shellSpec{
			shell:   "powershell",
			appPath: appPath,
			args:    args,
			cmdLine: buildCommandLine(append([]string{appPath}, args...)),
		}, nil

	case "bash":
		appPath, err := exec.LookPath("bash")
		if err != nil {
			return shellSpec{}, fmt.Errorf("specified shell 'bash' not found in system PATH (please install Git for Windows or WSL, or use default 'cmd')")
		}
		if !filepath.IsAbs(appPath) {
			return shellSpec{}, fmt.Errorf("resolved bash path %q is not absolute", appPath)
		}
		args := []string{"-c", req.Command}
		return shellSpec{
			shell:   "bash",
			appPath: appPath,
			args:    args,
			cmdLine: buildCommandLine(append([]string{appPath}, args...)),
		}, nil

	default:
		return shellSpec{}, fmt.Errorf("unsupported shell '%s' (supported shells: cmd, pwsh, powershell, bash)", req.Shell)
	}
}

func buildCmdFromSpec(spec shellSpec) *exec.Cmd {
	if spec.rawCmd {
		cmd := exec.Command(spec.appPath)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine:    spec.cmdLine,
			HideWindow: true,
		}
		return cmd
	}
	cmd := exec.Command(spec.appPath, spec.args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

// buildShellCmd 根据请求中的 Shell 契约构建目标子进程（复用 resolveShellSpec 单一事实来源）
func buildShellCmd(req protocol.RunJobRequest) (*exec.Cmd, error) {
	spec, err := resolveShellSpec(req)
	if err != nil {
		return nil, err
	}
	return buildCmdFromSpec(spec), nil
}
