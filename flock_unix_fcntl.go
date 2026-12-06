// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

// Copyright 2018 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This code implements the filelock API using POSIX 'fcntl' locks,
// which attach to an (inode, process) pair rather than a file descriptor.
// To avoid unlocking files prematurely when the same file is opened through different descriptors,
// we allow only one read-lock at a time.
//
// This code is adapted from the Go package (go.22):
// https://github.com/golang/go/blob/release-branch.go1.22/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go

//go:build aix || (solaris && !illumos)

package flock

import (
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L28
type lockType int16

// String returns the name of the function corresponding to lt
// (Lock, RLock, or Unlock).
// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock.go#L67
func (lt lockType) String() string {
	switch lt {
	case readLock:
		return "RLock"
	case writeLock:
		return "Lock"
	default:
		return "Unlock"
	}
}

// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L30-L33
const (
	readLock  lockType = unix.F_RDLCK
	writeLock lockType = unix.F_WRLCK
)

// inodeKey identifies a filesystem object.
// Inode numbers are only unique within a filesystem, so the device is part of
// the identity.
type inodeKey struct {
	device uint64
	inode  uint64
}

// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L37-L40
type inodeLock struct {
	owner   *Flock
	pending *Flock
	queue   []queuedLock
	// deferredClose holds descriptors that cannot be closed yet because doing
	// so would release another local owner's fcntl record lock.
	deferredClose []*os.File
}

type queuedLock struct {
	owner *Flock
	ready chan struct{}
}

type cmdType int

const (
	tryLock  cmdType = unix.F_SETLK
	waitLock cmdType = unix.F_SETLKW
	// maxFcntlDeadlockRetries bounds retries of process-granularity false
	// positive EDEADLK errors so a persistent error cannot spin forever.
	maxFcntlDeadlockRetries = 10
)

var (
	mu           sync.Mutex
	inodes       = map[*Flock]inodeKey{}
	locks        = map[inodeKey]inodeLock{}
	fcntlSetLock = setlkw
)

// inodeKeyFromFileInfo returns the device and inode identity of a file.
func inodeKeyFromFileInfo(info os.FileInfo) (inodeKey, error) {
	if info == nil {
		return inodeKey{}, errors.New("file information is unavailable")
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return inodeKey{}, errors.New("file information has no syscall.Stat_t identity")
	}

	return inodeKey{device: uint64(stat.Dev), inode: uint64(stat.Ino)}, nil
}

// Lock is a blocking call to try and take an exclusive file lock.
// It will wait until it is able to obtain the exclusive file lock.
// It's recommended that TryLock() be used over this function.
// This function may block the ability to query the current Locked() or RLocked() status due to a RW-mutex lock.
//
// If we are already exclusive-locked, this function short-circuits and
// returns immediately assuming it can take the mutex lock.
//
// If the *Flock has a shared lock (RLock),
// this may transparently replace the shared lock with an exclusive lock on some UNIX-like operating systems.
// Be careful when using exclusive locks in conjunction with shared locks (RLock()),
// because calling Unlock() may accidentally release the exclusive lock that was once a shared lock.
func (f *Flock) Lock() error {
	return f.lock(&f.l, writeLock)
}

// RLock is a blocking call to try and take a shared file lock.
// It will wait until it is able to obtain the shared file lock.
// It's recommended that TryRLock() be used over this function.
// This function may block the ability to query the current Locked() or RLocked() status due to a RW-mutex lock.
//
// If we are already shared-locked, this function short-circuits and
// returns immediately assuming it can take the mutex lock.
func (f *Flock) RLock() error {
	return f.lock(&f.r, readLock)
}

func (f *Flock) lock(locked *bool, flag lockType) error {
	f.m.Lock()
	defer f.m.Unlock()

	if *locked {
		return nil
	}

	if f.fh == nil {
		defer f.ensureFhState()
	}

	_, err := f.doLock(waitLock, flag, true)
	if err != nil {
		return err
	}

	*locked = true

	return nil
}

// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L48
func (f *Flock) doLock(cmd cmdType, lt lockType, blocking bool) (bool, error) {
	// POSIX locks apply per inode and process,
	// and the lock for an inode is released when *any* descriptor for that inode is closed.
	// So we need to synchronize access to each inode internally,
	// and must serialize lock and unlock calls that refer to the same inode through different descriptors.
	identity, err := f.resolveIdentity()
	if err != nil {
		return false, err
	}

	mu.Lock()

	if previous, dup := inodes[f]; dup && previous != identity {
		mu.Unlock()
		return false, &fs.PathError{
			Op:   lt.String(),
			Path: f.Path(),
			Err:  errors.New("inode for file changed since last Lock or RLock"),
		}
	}

	l := locks[identity]

	switch {
	case l.owner == f:
		mu.Unlock()
		return f.setKernelLock(identity, cmd, lt)

	case l.pending == f:
		mu.Unlock()
		return f.acquirePendingLock(identity, cmd, lt)

	case l.owner == nil && l.pending == nil:
		// No owner or pending acquisition: reserve the inode and try the
		// kernel lock. Ownership is assigned only after the kernel accepts it.
		l.pending = f
		inodes[f] = identity
		locks[identity] = l
		mu.Unlock()
		return f.acquirePendingLock(identity, cmd, lt)

	case !blocking:
		if f.fh != nil {
			// The descriptor was opened before the local owner was discovered
			// (for example while creating a missing lock file). Closing it now
			// would release the owner's record lock, so defer the close until
			// the owner unlocks.
			l.deferredClose = append(l.deferredClose, f.fh)
			f.fh = nil
			locks[identity] = l
		}
		mu.Unlock()
		return false, nil

	default:
		// Another local instance is using the inode. Wait for it to hand the
		// inode over before opening a descriptor or calling the kernel.
		wait := make(chan struct{})
		l.queue = append(l.queue, queuedLock{owner: f, ready: wait})
		inodes[f] = identity
		locks[identity] = l
		mu.Unlock()

		<-wait
		return f.doLock(cmd, lt, blocking)
	}
}

// resolveIdentity returns the device/inode identity for f, creating the lock
// file when it does not exist yet.
func (f *Flock) resolveIdentity() (inodeKey, error) {
	mu.Lock()
	defer mu.Unlock()

	if identity, ok := inodes[f]; ok {
		return identity, nil
	}

	if f.fh != nil {
		info, err := f.fh.Stat()
		if err != nil {
			return inodeKey{}, err
		}
		return inodeKeyFromFileInfo(info)
	}

	info, err := os.Stat(f.Path())
	if errors.Is(err, os.ErrNotExist) {
		// Serialize creation and registration so another local instance cannot
		// open and close a descriptor for the new inode in between.
		if err := f.setFh(f.flag); err != nil {
			return inodeKey{}, err
		}
		info, err = f.fh.Stat()
	}
	if err != nil {
		return inodeKey{}, err
	}

	return inodeKeyFromFileInfo(info)
}

// openAndVerify opens the lock file when necessary and verifies that the
// descriptor still refers to the expected inode.
func (f *Flock) openAndVerify(identity inodeKey) error {
	mu.Lock()
	defer mu.Unlock()

	if f.fh == nil {
		if err := f.setFh(f.flag); err != nil {
			return err
		}
	}

	info, err := f.fh.Stat()
	if err != nil {
		discardOrDeferFhLocked(f, identity)
		return err
	}

	openedIdentity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		discardOrDeferFhLocked(f, identity)
		return err
	}
	if openedIdentity != identity {
		discardOrDeferFhLocked(f, openedIdentity)
		return &fs.PathError{
			Op:   "open",
			Path: f.Path(),
			Err:  errors.New("inode for file changed while opening lock"),
		}
	}

	return nil
}

// discardOrDeferFhLocked closes a failed descriptor unless its inode is
// protected by a local owner or waiter. Closing any descriptor for an
// fcntl-locked inode can release the process's record lock, so the close is
// deferred until the protecting instance has unlocked.
// The caller holds mu.
func discardOrDeferFhLocked(f *Flock, identity inodeKey) {
	if f == nil || f.fh == nil {
		return
	}

	l := locks[identity]
	if l.owner != nil || l.pending != nil || len(l.queue) > 0 {
		l.deferredClose = append(l.deferredClose, f.fh)
		locks[identity] = l
		f.fh = nil
		return
	}

	f.resetFh()
}

// closeDeferredFhLocked releases descriptors retained for failed probes after
// the inode's owner has released its kernel lock.
// The caller holds mu.
func closeDeferredFhLocked(l *inodeLock) {
	for _, fh := range l.deferredClose {
		_ = fh.Close()
	}
	l.deferredClose = nil
}

// setKernelLock acquires or converts the kernel lock for an existing owner.
func (f *Flock) setKernelLock(identity inodeKey, cmd cmdType, lt lockType) (bool, error) {
	if err := f.openAndVerify(identity); err != nil {
		return false, err
	}

	err := setlkwWithDeadlockRetry(f.fh.Fd(), cmd, lt)
	if err != nil {
		if cmd == tryLock && (errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN)) {
			return false, nil
		}

		return false, &fs.PathError{
			Op:   lt.String(),
			Path: f.Path(),
			Err:  err,
		}
	}

	return true, nil
}

// acquirePendingLock attempts the kernel lock for an instance that has
// reserved the inode but does not own it yet.
func (f *Flock) acquirePendingLock(identity inodeKey, cmd cmdType, lt lockType) (bool, error) {
	if err := f.openAndVerify(identity); err != nil {
		f.resetFh()
		f.finishPendingLock(identity, false)
		return false, err
	}

	err := setlkwWithDeadlockRetry(f.fh.Fd(), cmd, lt)
	if err != nil {
		// No local owner exists while a pending acquisition is in flight, so
		// closing this descriptor before waking the next waiter cannot release
		// another local instance's record lock.
		f.resetFh()
		f.finishPendingLock(identity, false)

		if cmd == tryLock && (errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN)) {
			return false, nil
		}

		return false, &fs.PathError{
			Op:   lt.String(),
			Path: f.Path(),
			Err:  err,
		}
	}

	f.finishPendingLock(identity, true)

	return true, nil
}

// finishPendingLock records the result of a pending acquisition and hands the
// inode to the next waiter when the kernel lock was not acquired.
func (f *Flock) finishPendingLock(identity inodeKey, acquired bool) {
	mu.Lock()

	l := locks[identity]
	if l.pending != f {
		mu.Unlock()
		return
	}
	l.pending = nil

	if acquired {
		l.owner = f
		inodes[f] = identity
		locks[identity] = l
		mu.Unlock()
		return
	}

	delete(inodes, f)

	if len(l.queue) > 0 {
		next := l.queue[0]
		l.queue = l.queue[1:]
		l.pending = next.owner
		inodes[next.owner] = identity
		locks[identity] = l
		mu.Unlock()
		close(next.ready)
		return
	}

	if l.owner == nil {
		closeDeferredFhLocked(&l)
		delete(locks, identity)
	} else {
		locks[identity] = l
	}

	mu.Unlock()
}

// setlkwWithDeadlockRetry calls the kernel lock operation and retries spurious
// EDEADLK errors.
func setlkwWithDeadlockRetry(fd uintptr, cmd cmdType, lt lockType) error {
	// Spurious EDEADLK errors arise on platforms that compute deadlock graphs at
	// the process, rather than thread, level. Consider processes P and Q, with
	// threads P.1, P.2, and Q.3. The following trace is NOT a deadlock, but will be
	// reported as a deadlock on systems that consider only process granularity:
	//
	// 	P.1 locks file A.
	// 	Q.3 locks file B.
	// 	Q.3 blocks on file A.
	// 	P.2 blocks on file B. (This is erroneously reported as a deadlock.)
	// 	P.1 unlocks file A.
	// 	Q.3 unblocks and locks file A.
	// 	Q.3 unlocks files A and B.
	// 	P.2 unblocks and locks file B.
	// 	P.2 unlocks file B.
	//
	// These spurious errors were observed in practice on AIX and Solaris in
	// cmd/go: see https://golang.org/issue/32817.
	//
	// We work around this bug by retrying EDEADLK a bounded number of times.
	// If there really is a lock-ordering bug between the interacting processes,
	// the retries delay the error instead of spinning forever.
	//
	// In the above example, that changes the trace to:
	//
	// 	P.1 locks file A.
	// 	Q.3 locks file B.
	// 	Q.3 blocks on file A.
	// 	P.2 spuriously fails to lock file B and goes to sleep.
	// 	P.1 unlocks file A.
	// 	Q.3 unblocks and locks file A.
	// 	Q.3 unlocks files A and B.
	// 	P.2 wakes up and locks file B.
	// 	P.2 unlocks file B.
	//
	// We know that the retry loop will not introduce a *spurious* livelock
	// because, according to the POSIX specification, EDEADLK is only to be
	// returned when “the lock is blocked by a lock from another process”.
	// If that process is blocked on some lock that we are holding, then the
	// resulting livelock is due to a real deadlock (and would manifest as such
	// when using, for example, the flock implementation of this package).
	// If the other process is *not* blocked on some other lock that we are
	// holding, then it will eventually release the requested lock.

	nextSleep := 1 * time.Millisecond
	const maxSleep = 500 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := fcntlSetLock(fd, cmd, lt)
		if !errors.Is(err, unix.EDEADLK) {
			return err
		}
		// A persistent EDEADLK is not necessarily spurious: another process
		// may really be blocked on a lock this process holds. Return the error
		// instead of retrying forever.
		if attempt >= maxFcntlDeadlockRetries {
			return err
		}

		time.Sleep(nextSleep)

		nextSleep += nextSleep
		if nextSleep > maxSleep {
			nextSleep = maxSleep
		}
		// Apply 10% jitter to avoid synchronizing collisions when we finally unblock.
		nextSleep += time.Duration((0.1*rand.Float64() - 0.05) * float64(nextSleep))
	}
}

func (f *Flock) Unlock() error {
	f.m.Lock()
	defer f.m.Unlock()

	// If we aren't locked or if the lockfile instance is nil
	// just return a nil error because we are unlocked.
	if (!f.l && !f.r) || f.fh == nil {
		return nil
	}

	if err := f.doUnlock(); err != nil {
		return err
	}

	f.reset()

	return nil
}

// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L163
func (f *Flock) doUnlock() (err error) {
	mu.Lock()

	identity, ok := inodes[f]
	l := locks[identity]
	isOwner := ok && l.owner == f

	mu.Unlock()

	if !isOwner {
		return nil
	}

	if err := setlkw(f.fh.Fd(), waitLock, unix.F_UNLCK); err != nil {
		return err
	}

	// Closing any descriptor for this inode can release this process's record
	// lock. Close the old owner's descriptor before waking a queued waiter, so
	// the waiter's subsequent F_SETLKW acquisition cannot be undone by this close.
	f.resetFh()

	mu.Lock()

	l = locks[identity]
	if l.owner != f {
		mu.Unlock()
		return nil
	}

	closeDeferredFhLocked(&l)

	l.owner = nil
	delete(inodes, f)

	if len(l.queue) > 0 {
		next := l.queue[0]
		l.queue = l.queue[1:]
		l.pending = next.owner
		inodes[next.owner] = identity
		locks[identity] = l
		mu.Unlock()
		close(next.ready)
		return nil
	}

	if l.pending == nil {
		delete(locks, identity)
	} else {
		locks[identity] = l
	}

	mu.Unlock()

	return nil
}

// TryLock is the preferred function for taking an exclusive file lock.
// This function takes an RW-mutex lock before it tries to lock the file,
// so there is the possibility that this function may block for a short time
// if another goroutine is trying to take any action.
//
// The actual file lock is non-blocking.
// If we are unable to get the exclusive file lock,
// the function will return false instead of waiting for the lock.
// If we get the lock, we also set the *Flock instance as being exclusive-locked.
func (f *Flock) TryLock() (bool, error) {
	return f.try(&f.l, writeLock)
}

// TryRLock is the preferred function for taking a shared file lock.
// This function takes an RW-mutex lock before it tries to lock the file,
// so there is the possibility that this function may block for a short time
// if another goroutine is trying to take any action.
//
// The actual file lock is non-blocking.
// If we are unable to get the shared file lock,
// the function will return false instead of waiting for the lock.
// If we get the lock, we also set the *Flock instance as being share-locked.
func (f *Flock) TryRLock() (bool, error) {
	return f.try(&f.r, readLock)
}

func (f *Flock) try(locked *bool, flag lockType) (bool, error) {
	f.m.Lock()
	defer f.m.Unlock()

	if *locked {
		return true, nil
	}

	if f.fh == nil {
		defer f.ensureFhState()
	}

	hasLock, err := f.doLock(tryLock, flag, false)
	if err != nil {
		return false, err
	}

	*locked = hasLock

	return hasLock, nil
}

// setlkw calls FcntlFlock with cmd for the entire file indicated by fd.
// https://github.com/golang/go/blob/09aeb6e33ab426eff4676a3baf694d5a3019e9fc/src/cmd/go/internal/lockedfile/internal/filelock/filelock_fcntl.go#L198
func setlkw(fd uintptr, cmd cmdType, lt lockType) error {
	for {
		err := unix.FcntlFlock(fd, int(cmd), &unix.Flock_t{
			Type:   int16(lt),
			Whence: io.SeekStart,
			Start:  0,
			Len:    0, // All bytes.
		})
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
