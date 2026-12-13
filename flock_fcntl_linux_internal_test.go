//go:build linux && flock_fcntl

package flock

import "os"

const fcntlOnLinux = true

func fileOpts() []Option { return []Option{SetFlag(os.O_CREATE | os.O_RDWR)} }
