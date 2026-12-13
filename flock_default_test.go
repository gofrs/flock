//go:build !js && !plan9 && !wasip1 && !(linux && flock_fcntl)

package flock_test

import "github.com/gofrs/flock"

const fcntlOnLinux = false

func fileOpts() []flock.Option { return nil }
