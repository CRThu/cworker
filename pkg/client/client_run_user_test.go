package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"cworker/pkg/protocol"
)

func TestRunJobUserCapabilityGate(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())

	t.Run("rejects old worker without run_as_user capability without calling run", func(t *testing.T) {
		var runCalled atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				_ = json.NewEncoder(w).Encode(protocol.NodeInfo{
					Name:    "old-node",
					Status:  protocol.NodeStatusOnline,
					Version: "1.10.3",
				})
			case "/api/v1/jobs/run":
				runCalled.Store(true)
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		_, err := cli.RunJobWithContext(context.Background(), protocol.RunJobRequest{
			Node:    target,
			Command: "whoami",
			User:    protocol.ActiveUserSession,
		}, "")
		if err == nil {
			t.Fatal("expected error when worker does not advertise run_as_user capability")
		}
		if !strings.Contains(err.Error(), protocol.CapabilityRunAsUser) {
			t.Fatalf("error should mention %q, got: %v", protocol.CapabilityRunAsUser, err)
		}
		if runCalled.Load() {
			t.Fatal("must not dispatch /api/v1/jobs/run when capability check fails")
		}
	})

	t.Run("dispatches user field when worker advertises capability", func(t *testing.T) {
		var gotUser string
		var healthCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				healthCalls.Add(1)
				_ = json.NewEncoder(w).Encode(protocol.NodeInfo{
					Name:         "new-node",
					Status:       protocol.NodeStatusOnline,
					Version:      "1.12.0",
					Capabilities: []string{protocol.CapabilityRunAsUser},
				})
			case "/api/v1/jobs/run":
				var req protocol.RunJobRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode run req: %v", err)
				}
				gotUser = req.User
				_ = json.NewEncoder(w).Encode(protocol.JobInfo{
					ID:     "job-1234",
					Node:   "new-node",
					User:   `WS\Carrot`,
					Status: protocol.JobStatusRunning,
				})
			}
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		info, err := cli.RunJobWithContext(context.Background(), protocol.RunJobRequest{
			Node:    target,
			Command: "whoami",
			User:    "Carrot",
		}, "")
		if err != nil {
			t.Fatalf("RunJobWithContext failed: %v", err)
		}
		if healthCalls.Load() != 1 {
			t.Fatalf("expected 1 health probe, got %d", healthCalls.Load())
		}
		if gotUser != "Carrot" {
			t.Fatalf("got req.User=%q, want Carrot", gotUser)
		}
		if info.User != `WS\Carrot` {
			t.Fatalf("got info.User=%q, want WS\\Carrot", info.User)
		}
	})

	t.Run("default empty user skips health probe", func(t *testing.T) {
		var healthCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				healthCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(protocol.JobInfo{ID: "job-0001", Status: protocol.JobStatusRunning})
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		if _, err := cli.RunJobWithContext(context.Background(), protocol.RunJobRequest{
			Node:    target,
			Command: "whoami",
		}, ""); err != nil {
			t.Fatalf("RunJobWithContext failed: %v", err)
		}
		if healthCalls.Load() != 0 {
			t.Fatalf("expected 0 health probes for default SYSTEM run, got %d", healthCalls.Load())
		}
	})

	t.Run("rejects whitespace-only user without dispatching", func(t *testing.T) {
		var called atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		if _, err := cli.RunJobWithContext(context.Background(), protocol.RunJobRequest{
			Node:    target,
			Command: "whoami",
			User:    "   ",
		}, ""); err == nil {
			t.Fatal("expected error for whitespace-only user")
		}
		if called.Load() {
			t.Fatal("must not call worker when user is whitespace-only")
		}
	})

	t.Run("does not persist explicitToken when capability probe fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				_ = json.NewEncoder(w).Encode(protocol.NodeInfo{Name: "old-node", Version: "1.10.3"})
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		if _, err := cli.RunJobWithContext(context.Background(), protocol.RunJobRequest{
			Node:    target,
			Command: "whoami",
			User:    protocol.ActiveUserSession,
		}, "secret-tok"); err == nil {
			t.Fatal("expected error for old worker")
		}
		nodes, err := cli.LoadKnownNodes()
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) != 0 {
			t.Fatalf("explicitToken must not be persisted on failed capability probe, got %+v", nodes)
		}
	})
}

func TestCatWithSlice_404FallbackDistinction(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())

	t.Run("does not download fallback on Worker file not found 404", func(t *testing.T) {
		var dlCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/fs/cat":
				http.Error(w, "file not found", http.StatusNotFound)
			case "/api/v1/fs/download":
				dlCalls.Add(1)
				http.Error(w, "file not found", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		var out bytes.Buffer
		if err := cli.CatWithSlice(context.Background(), target, `C:\missing.txt`, protocol.TextSliceOptions{}, &out); err == nil {
			t.Fatal("expected error for missing file")
		}
		if dlCalls.Load() != 0 {
			t.Fatalf("must not fire /api/v1/fs/download on Worker file-not-found 404, got %d calls", dlCalls.Load())
		}
	})

	t.Run("falls back to download on legacy mux missing route 404", func(t *testing.T) {
		var dlCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/fs/cat":
				http.NotFound(w, r) // Go mux default "404 page not found"
			case "/api/v1/fs/download":
				dlCalls.Add(1)
				content := []byte("line1\nline2\n")
				sum := sha256.Sum256(content)
				w.Header().Set("X-File-SHA256", hex.EncodeToString(sum[:]))
				_, _ = w.Write(content)
			}
		}))
		defer srv.Close()

		cli := NewClient(WithDataDir(t.TempDir()))
		target := strings.TrimPrefix(srv.URL, "http://")
		var out bytes.Buffer
		if err := cli.CatWithSlice(context.Background(), target, `C:\legacy.txt`, protocol.TextSliceOptions{Tail: 1}, &out); err != nil {
			t.Fatalf("legacy fallback failed: %v", err)
		}
		if dlCalls.Load() != 1 || !strings.Contains(out.String(), "line2") {
			t.Fatalf("unexpected fallback result: dlCalls=%d out=%q", dlCalls.Load(), out.String())
		}
	})
}
