//go:build aix || android || darwin || dragonfly || freebsd || illumos || ios || linux || netbsd || openbsd || solaris

package Perf

import (
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/tauruscorpius/appcommon/Log"
)

var enableSignalPProfOnce sync.Once

// EnableSignalPProf enables local SIGUSR1 start and SIGUSR2 stop controls.
func EnableSignalPProf() error {
	enableSignalPProfOnce.Do(func() {
		signals := make(chan os.Signal, 2)
		signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
		go func() {
			for sig := range signals {
				switch sig {
				case syscall.SIGUSR1:
					if _, err := StartLocalPProf(); err != nil {
						Log.Errorf("start local pprof by signal failed: %v\n", err)
					}
				case syscall.SIGUSR2:
					if err := StopPerfProfile(); err != nil {
						Log.Errorf("stop local pprof by signal failed: %v\n", err)
					}
				}
			}
		}()
	})
	return nil
}
