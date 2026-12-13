//go:build !js && !plan9 && !wasip1 && !(linux && flock_fcntl)

package flock

const fcntlOnLinux = false

func fileOpts() []Option { return nil }
