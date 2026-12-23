package Perf

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tauruscorpius/appcommon/Log"
	"github.com/tauruscorpius/appcommon/Utility/UUID"
)

const (
	localPProfTTL     = 5 * time.Minute
	shutdownTimeout   = 3 * time.Second
	pprofSocketSubdir = "pprof"
)

type PerfProfServer struct {
	rw         sync.Mutex
	server     *http.Server
	listener   net.Listener
	timer      *time.Timer
	socketPath string
	id         string
}

var profServer PerfProfServer

func CheckPerfProfile() string {
	return profServer.check()
}

// StartLocalPProf starts a temporary pprof server on a user-only Unix socket.
// The server is always stopped automatically after five minutes.
func StartLocalPProf() (string, error) {
	return profServer.start(localPProfTTL)
}

func StopPerfProfile() error {
	return profServer.stopCurrent("", "signal")
}

func (t *PerfProfServer) start(ttl time.Duration) (string, error) {
	if ttl <= 0 || ttl > localPProfTTL {
		return "", fmt.Errorf("invalid pprof TTL: %s", ttl)
	}

	t.rw.Lock()
	defer t.rw.Unlock()

	if t.server != nil {
		return "", errors.New("pprof server already started at " + t.socketPath)
	}

	homeDir := os.Getenv("HOME")
	if homeDir == "" || !filepath.IsAbs(homeDir) {
		return "", errors.New("HOME must be an absolute path for local pprof")
	}
	socketDir := filepath.Join(homeDir, "log", pprofSocketSubdir)
	if err := os.MkdirAll(socketDir, 0700); err != nil {
		return "", fmt.Errorf("create pprof socket directory: %w", err)
	}
	if err := os.Chmod(socketDir, 0700); err != nil {
		return "", fmt.Errorf("secure pprof socket directory: %w", err)
	}

	socketPath := filepath.Join(socketDir, fmt.Sprintf("%d.sock", os.Getpid()))
	if err := removeStaleSocket(socketPath); err != nil {
		return "", err
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return "", fmt.Errorf("listen on pprof Unix socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath)
		return "", fmt.Errorf("secure pprof Unix socket: %w", err)
	}

	id := UUID.GetUid()
	server := &http.Server{
		Handler:           newPProfMux(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}

	t.server = server
	t.listener = listener
	t.socketPath = socketPath
	t.id = id
	t.timer = time.AfterFunc(ttl, func() {
		if err := t.stopCurrent(id, "expired"); err != nil {
			Log.Errorf("stop expired local pprof failed: %v\n", err)
		}
	})

	go func() {
		Log.Criticalf("Local pprof started, socket=%s, expires in %s\n", socketPath, ttl)
		err := server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			Log.Errorf("local pprof server failed: %v\n", err)
		}
		t.finishCurrent(id)
	}()

	return socketPath, nil
}

func newPProfMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

func removeStaleSocket(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect existing pprof socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("refusing to remove non-socket pprof path: " + socketPath)
	}
	if err := os.Remove(socketPath); err != nil {
		return fmt.Errorf("remove stale pprof socket: %w", err)
	}
	return nil
}

func (t *PerfProfServer) check() string {
	t.rw.Lock()
	defer t.rw.Unlock()

	if t.server == nil {
		return "not running"
	}
	return "running on Unix socket " + t.socketPath
}

func (t *PerfProfServer) stopCurrent(id, reason string) error {
	t.rw.Lock()
	if t.server == nil || (id != "" && t.id != id) {
		t.rw.Unlock()
		return nil
	}

	server := t.server
	listener := t.listener
	timer := t.timer
	socketPath := t.socketPath
	t.server = nil
	t.listener = nil
	t.timer = nil
	t.socketPath = ""
	t.id = ""
	t.rw.Unlock()

	if timer != nil {
		timer.Stop()
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	err := server.Shutdown(ctx)
	cancel()
	if listener != nil {
		_ = listener.Close()
	}
	removeErr := os.Remove(socketPath)
	if removeErr != nil && !os.IsNotExist(removeErr) && err == nil {
		err = removeErr
	}

	Log.Criticalf("Local pprof stopped, reason=%s\n", reason)
	if err != nil {
		return fmt.Errorf("stop local pprof: %w", err)
	}
	return nil
}

func (t *PerfProfServer) finishCurrent(id string) {
	t.rw.Lock()
	if t.id != id {
		t.rw.Unlock()
		return
	}
	timer := t.timer
	socketPath := t.socketPath
	t.server = nil
	t.listener = nil
	t.timer = nil
	t.socketPath = ""
	t.id = ""
	t.rw.Unlock()

	if timer != nil {
		timer.Stop()
	}
	_ = os.Remove(socketPath)
}
