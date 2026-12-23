//go:build !aix && !android && !darwin && !dragonfly && !freebsd && !illumos && !ios && !linux && !netbsd && !openbsd && !solaris

package Perf

import "errors"

func EnableSignalPProf() error {
	return errors.New("signal-controlled pprof is not supported on this platform")
}
