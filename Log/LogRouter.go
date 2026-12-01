package Log

import (
	"fmt"
	"os"
	"sync"

	"github.com/tauruscorpius/logrus"
)

const maxStartupLogBufferSize = 1024 * 1024

type startupLogEntry struct {
	level logrus.Level
	data  []byte
}

// logOutputRouter keeps logging available before the rolling writer is ready.
// Startup errors are written synchronously to stderr, while all startup entries
// are retained in a bounded buffer and replayed when SetOutput is called.
type logOutputRouter struct {
	mu           sync.Mutex
	target       *BufferedLogWriter
	startup      []startupLogEntry
	startupBytes int
	droppedBytes int64
}

func newLogOutputRouter() *logOutputRouter {
	return &logOutputRouter{}
}

func (r *logOutputRouter) Write(p []byte) (int, error) {
	return r.WriteLevel(logrus.InfoLevel, p)
}

func (r *logOutputRouter) WriteLevel(level logrus.Level, p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.target != nil {
		return r.target.WriteLevel(level, p)
	}

	r.appendStartupLocked(level, p)
	if level <= logrus.CriticalLevel {
		_, _ = os.Stderr.Write(p)
	}
	return len(p), nil
}

func (r *logOutputRouter) appendStartupLocked(level logrus.Level, p []byte) {
	data := append([]byte(nil), p...)
	if len(data) > maxStartupLogBufferSize {
		r.droppedBytes += int64(len(data) - maxStartupLogBufferSize)
		data = data[len(data)-maxStartupLogBufferSize:]
	}

	for r.startupBytes+len(data) > maxStartupLogBufferSize && len(r.startup) > 0 {
		r.droppedBytes += int64(len(r.startup[0].data))
		r.startupBytes -= len(r.startup[0].data)
		r.startup = r.startup[1:]
	}
	r.startup = append(r.startup, startupLogEntry{level: level, data: data})
	r.startupBytes += len(data)
}

func (r *logOutputRouter) setTarget(target *BufferedLogWriter) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.droppedBytes > 0 {
		warning := []byte(fmt.Sprintf("startup log buffer overflow, discarded %d bytes\n", r.droppedBytes))
		if _, err := target.WriteLevel(logrus.WarnLevel, warning); err != nil {
			return err
		}
	}
	for _, entry := range r.startup {
		if _, err := target.WriteLevel(entry.level, entry.data); err != nil {
			return err
		}
	}

	r.target = target
	r.startup = nil
	r.startupBytes = 0
	r.droppedBytes = 0
	return nil
}

func (r *logOutputRouter) clearTarget(target *BufferedLogWriter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.target == target {
		r.target = nil
	}
}
