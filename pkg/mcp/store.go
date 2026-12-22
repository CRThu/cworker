package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// jsonFileStore 单点封装带跨进程文件锁、SHA-256 内容摘要缓存与原子 0600 落盘的 JSON 文件存储
// 说明：不依赖粗粒度文件系统 mtime（Windows NTFS 默认 ~15.6ms），直接校验内容哈希杜绝陈旧缓存。
type jsonFileStore[T any] struct {
	path       string
	label      string
	newDefault func() T
	normalize  func(*T)
	clone      func(T) T

	mu     sync.Mutex
	cached T
	digest [sha256.Size]byte
	loaded bool
}

func newJSONFileStore[T any](path, label string, newDefault func() T, normalize func(*T), clone func(T) T) *jsonFileStore[T] {
	return &jsonFileStore[T]{
		path:       path,
		label:      label,
		newDefault: newDefault,
		normalize:  normalize,
		clone:      clone,
	}
}

func (s *jsonFileStore[T]) Path() string {
	return s.path
}

// Read 获取最新数据副本（按内容 SHA-256 校验，杜绝 Windows 粗粒度 mtime 导致的陈旧缓存）
func (s *jsonFileStore[T]) Read() (T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	val, err := s.loadLocked()
	if err != nil {
		var zero T
		return zero, err
	}
	return s.clone(val), nil
}

// mutate 在进程内互斥锁 + 跨进程文件锁双重保护下执行变更（不额外克隆返回值，降低写路径开销）
func (s *jsonFileStore[T]) mutate(fn func(*T) (save bool, err error), out *T) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		return fmt.Errorf("create %s dir failed: %w", s.label, err)
	}

	return withFileLock(s.path, func() error {
		val, err := s.loadLocked()
		if err != nil {
			return err
		}
		save, err := fn(&val)
		if err != nil {
			return err
		}
		if save {
			if err := s.saveLocked(val); err != nil {
				return err
			}
		}
		if out != nil {
			*out = s.clone(val)
		}
		return nil
	})
}

// Update 在进程内互斥锁 + 跨进程文件锁双重保护下完成 读取 -> 变更 -> 条件原子落盘，并返回最新副本
func (s *jsonFileStore[T]) Update(fn func(*T) (save bool, err error)) (T, error) {
	var result T
	if err := s.mutate(fn, &result); err != nil {
		var zero T
		return zero, err
	}
	return result, nil
}

func (s *jsonFileStore[T]) loadLocked() (T, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			def := s.newDefault()
			s.cached = def
			s.digest = [sha256.Size]byte{}
			s.loaded = true
			return s.clone(def), nil
		}
		var zero T
		return zero, fmt.Errorf("read %s failed: %w", s.label, err)
	}

	sum := sha256.Sum256(data)
	if s.loaded && sum == s.digest {
		return s.clone(s.cached), nil
	}

	val := s.newDefault()
	if len(strings.TrimSpace(string(data))) == 0 {
		var zero T
		return zero, fmt.Errorf("parse %s %q failed: file is empty", s.label, s.path)
	}
	if err := json.Unmarshal(data, &val); err != nil {
		var zero T
		return zero, fmt.Errorf("parse %s %q failed: %w", s.label, s.path, err)
	}
	if s.normalize != nil {
		s.normalize(&val)
	}
	s.cached = val
	s.digest = sum
	s.loaded = true
	return s.clone(val), nil
}

func (s *jsonFileStore[T]) saveLocked(val T) error {
	if s.normalize != nil {
		s.normalize(&val)
	}
	data, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s failed: %w", s.label, err)
	}
	data = append(data, '\n')
	if err := atomicWriteFile(s.path, data, 0600); err != nil {
		return err
	}
	s.digest = sha256.Sum256(data)
	s.cached = s.clone(val)
	s.loaded = true
	return nil
}

// atomicWriteFile 原子写入目标文件。
// 注意：Windows 下 os.File.Chmod(0600) 仅影响只读位而不修改 NTFS ACL，请勿将 --data-dir 置于多用户共享目录。
func atomicWriteFile(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, filepath.Base(target)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file failed: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file failed: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file failed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file failed: %w", err)
	}

	// Windows 下并发读取或杀毒扫描可能触发瞬时共享冲突，做短退避重试
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(tmpPath, target); renameErr == nil {
			cleanup = false
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return fmt.Errorf("atomic replace %q failed: %w", target, renameErr)
}
