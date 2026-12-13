//go:build linux && flock_fcntl

package flock_test

import (
	"os"

	"github.com/gofrs/flock"
)

const fcntlOnLinux = true

func fileOpts() []flock.Option {
	return []flock.Option{flock.SetFlag(os.O_CREATE | os.O_RDWR)}
}
