package Perf

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalPProfLifecycle(t *testing.T) {
	home := shortTempDir(t)
	t.Setenv("HOME", home)
	defer StopPerfProfile()

	socketPath, err := StartLocalPProf()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(socketPath, filepath.Join(home, "log", "pprof")) {
		t.Fatalf("unexpected socket path %q", socketPath)
	}

	assertPermission(t, filepath.Dir(socketPath), 0700)
	assertPermission(t, socketPath, 0600)

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	client := &http.Client{Transport: transport, Timeout: time.Second}
	defer transport.CloseIdleConnections()

	resp, err := client.Get("http://localhost/debug/pprof/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "profile") {
		t.Fatalf("unexpected pprof response: status=%d body=%q", resp.StatusCode, body)
	}

	if err := StopPerfProfile(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("socket still exists after stop: %v", err)
	}
	if got := CheckPerfProfile(); got != "not running" {
		t.Fatalf("unexpected status %q", got)
	}
}

func TestLocalPProfExpires(t *testing.T) {
	t.Setenv("HOME", shortTempDir(t))
	defer StopPerfProfile()

	socketPath, err := profServer.start(20 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socketPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("pprof socket was not removed after TTL")
}

func TestLocalPProfRejectsNonSocketPath(t *testing.T) {
	home := shortTempDir(t)
	t.Setenv("HOME", home)
	socketDir := filepath.Join(home, "log", "pprof")
	if err := os.MkdirAll(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(socketDir, fmt.Sprintf("%d.sock", os.Getpid()))
	if err := os.WriteFile(socketPath, []byte("do not remove"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := StartLocalPProf(); err == nil || !strings.Contains(err.Error(), "non-socket") {
		t.Fatalf("expected non-socket rejection, got %v", err)
	}
	data, err := os.ReadFile(socketPath)
	if err != nil || string(data) != "do not remove" {
		t.Fatalf("non-socket path was changed: data=%q err=%v", data, err)
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "appcommon-pprof-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func assertPermission(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s permission=%o, want %o", path, got, want)
	}
}
