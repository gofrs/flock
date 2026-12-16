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

//go:build aix || (solaris && !illumos) || (linux && flock_fcntl)

package flock

import (
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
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
	// so would release another local owner's fcntl record lock. It is bounded
	// by maxDeferredClosesPerInode.
	deferredClose []*os.File
	// overflowClose holds verified descriptors beyond the per-inode limit.
	// They remain attributed to this inode and are counted by the global
	// limit, but they are drained only when this inode is safe to close.
	overflowClose []*os.File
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
	// openReservations accounts for descriptors that are being opened or are
	// attached to a queued Flock. Keeping the reservation until handoff makes
	// the deferred-close limit safe under concurrent opens.
	openReservations = map[*Flock]inodeKey{}
	// unknownDeferred holds descriptors whose inode identity could not be
	// determined. They are closed only when no local fcntl lock remains.
	unknownDeferred []*os.File
)

// inodeKeyFromFileInfo returns the device and inode identity of a file.
func inodeKeyFromFileInfo(info os.FileInfo) (inodeKey, error) {
	if info == nil {
		return inodeKey{}, errFileInfoUnavailable
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return inodeKey{}, errFileInfoNoStatT
	}

	return inodeKey{device: stat.Dev, inode: stat.Ino}, nil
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

		//nolint:err113 // This is already a typed error.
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
			releaseOpenDescriptorLocked(f)

			if retainedDescriptorCountLocked(identity) >= maxDeferredClosesPerInode {
				unknownDeferred = append(unknownDeferred, f.fh)
			} else {
				l.deferredClose = append(l.deferredClose, f.fh)
			}

			f.fh = nil
			locks[identity] = l
		}
		mu.Unlock()

		return false, nil

	default:
		// Reserve capacity for the descriptor this request will open when it
		// reaches the head of the queue. Later waiters must not consume the
		// slot that the head needs for its handoff open, or a descriptorless
		// head would fail after the owner unlocks.
		if err := reserveOpenDescriptorLocked(f, identity, true); err != nil {
			mu.Unlock()
			return false, &fs.PathError{Op: lt.String(), Path: f.Path(), Err: err}
		}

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

	if identity, ok := inodes[f]; ok {
		mu.Unlock()
		return identity, nil
	}

	fh := f.fh
	mu.Unlock()

	if fh != nil {
		// Descriptor metadata can block on a remote or unhealthy filesystem.
		// Do not hold the process-wide coordinator while asking for it.
		info, err := fh.Stat()
		if err != nil {
			mu.Lock()
			deferUnknownFhLocked(f)
			mu.Unlock()

			return inodeKey{}, err
		}

		return inodeKeyFromFileInfo(info)
	}

	// O_EXCL must reach open(2) so the kernel reports EEXIST. Reserve capacity
	// before an exclusive create, but do not reserve or pre-check an existing
	// entry: open(2) remains the authority for EEXIST and other path errors.
	if f.flag&os.O_CREATE != 0 && f.flag&os.O_EXCL != 0 {
		if _, lstatErr := os.Lstat(f.Path()); errors.Is(lstatErr, os.ErrNotExist) {
			if err := reserveOpenDescriptor(f, inodeKey{}, false); err != nil {
				return inodeKey{}, &fs.PathError{Op: "open", Path: f.Path(), Err: err}
			}

			if err := f.setFh(f.flag); err != nil {
				releaseOpenDescriptor(f)
				return inodeKey{}, err
			}

			return f.finishOpenResolve(inodeKey{}, false, false, true)
		}

		if err := f.setFh(f.flag); err != nil {
			return inodeKey{}, err
		}

		return f.finishOpenResolve(inodeKey{}, false, false, false)
	}

	info, statErr := os.Stat(f.Path())
	if statErr == nil {
		identity, err := inodeKeyFromFileInfo(info)
		if err != nil {
			return inodeKey{}, err
		}

		// O_NOFOLLOW must reject a symlink even when the target inode has
		// exhausted its retention budget. Check the final component without
		// following it before charging the target's budget.
		if f.flag&unix.O_NOFOLLOW != 0 {
			linfo, lstatErr := os.Lstat(f.Path())
			if lstatErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				// Let open(2) return ELOOP without taking a reservation.
				if err := f.setFh(f.flag); err != nil {
					return inodeKey{}, err
				}

				return f.finishOpenResolve(inodeKey{}, false, false, false)
			}

			if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
				// Let open(2) report the path error without charging an inode.
				if err := f.setFh(f.flag); err != nil {
					return inodeKey{}, err
				}

				return f.finishOpenResolve(inodeKey{}, false, false, false)
			}
		}

		// O_NOFOLLOW alone does not require a descriptor before the local
		// contention decision; the eventual open still carries O_NOFOLLOW.
		truncateRegular := f.flag&os.O_TRUNC != 0
		if !truncateRegular {
			return identity, nil
		}

		// Open without O_TRUNC, then truncate only after the descriptor is
		// verified. A replacement must not be truncated before that check.
		return f.openAndResolve(identity, true, f.flag&^os.O_TRUNC, true)
	}

	if !errors.Is(statErr, os.ErrNotExist) && f.flag&unix.O_NOFOLLOW == 0 {
		return inodeKey{}, statErr
	}

	if errors.Is(statErr, os.ErrNotExist) && f.flag&unix.O_NOFOLLOW != 0 {
		// A dangling symlink returns ENOENT from Stat but must still be
		// rejected by O_NOFOLLOW before local contention is considered.
		if linfo, lstatErr := os.Lstat(f.Path()); lstatErr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			if err := f.setFh(f.flag); err != nil {
				return inodeKey{}, err
			}

			return f.finishOpenResolve(inodeKey{}, false, false, false)
		}
	}

	// If the file is missing, creation must happen now so the lock is attached
	// to the file this request created. O_NOFOLLOW also opens now so the kernel
	// can reject a symlink before local contention is reported.
	return f.openAndResolve(inodeKey{}, false, f.flag, false)
}

// openAndResolve reserves descriptor capacity before opening and then
// resolves and verifies the opened inode. The caller has already determined
// whether the path identity is known.
func (f *Flock) openAndResolve(identity inodeKey, identityKnown bool, openFlag int, truncateRegular bool) (inodeKey, error) {
	if err := reserveOpenDescriptor(f, identity, identityKnown); err != nil {
		return inodeKey{}, &fs.PathError{Op: "open", Path: f.Path(), Err: err}
	}

	if err := f.setFh(openFlag); err != nil {
		releaseOpenDescriptor(f)
		return inodeKey{}, err
	}

	return f.finishOpenResolve(identity, identityKnown, truncateRegular, true)
}

// finishOpenResolve checks a descriptor after it has been opened. If its
// identity cannot be established, it is quarantined instead of being closed
// by ensureFhState, which could release another local owner's record lock.
func (f *Flock) finishOpenResolve(identity inodeKey, identityKnown, truncateRegular, reserved bool) (inodeKey, error) {
	info, err := f.fh.Stat()
	if err != nil {
		mu.Lock()
		deferUnknownFhLocked(f)
		mu.Unlock()

		return inodeKey{}, err
	}

	openedIdentity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		mu.Lock()
		deferUnknownFhLocked(f)
		mu.Unlock()

		return inodeKey{}, err
	}

	if identityKnown && openedIdentity != identity {
		mu.Lock()
		discardOrDeferFhLocked(f, openedIdentity)
		mu.Unlock()

		return inodeKey{}, &fs.PathError{
			Op:   "open",
			Path: f.Path(),
			Err:  errInodeChangedWhileOpening,
		}
	}

	if truncateRegular && info.Mode().IsRegular() {
		var truncateErr error
		if f.flag&(os.O_WRONLY|os.O_RDWR) != 0 {
			truncateErr = f.fh.Truncate(0)
		} else {
			// A read-only descriptor cannot truncate on Linux. Preserve the
			// caller's read-only lock semantics by truncating through a
			// separately verified writable descriptor.
			truncateErr = f.truncateReadOnlyRegular(openedIdentity)
		}

		if truncateErr != nil {
			mu.Lock()
			discardOrDeferFhLocked(f, openedIdentity)
			mu.Unlock()

			return inodeKey{}, truncateErr
		}
	}

	mu.Lock()
	if !reserved {
		// A successful open that skipped reservation (for example because a
		// symlink was replaced between the check and open) joins normal
		// accounting once its identity is known.
		if err := reserveOpenDescriptorLocked(f, openedIdentity, true); err != nil {
			if hasLocalUseLocked(openedIdentity) {
				discardOrDeferFhLocked(f, openedIdentity)
				mu.Unlock()

				return openedIdentity, nil
			}

			f.resetFh()
			mu.Unlock()

			return inodeKey{}, &fs.PathError{Op: "open", Path: f.Path(), Err: err}
		}
	} else if !updateOpenReservationLocked(f, openedIdentity) {
		// The pathname raced to an inode whose per-inode retention budget is
		// already full. Keep the verified descriptor charged to the global
		// limit under its actual identity rather than in the unknown pool.
		discardOrDeferFhLocked(f, openedIdentity)
	}
	mu.Unlock()

	return openedIdentity, nil
}

// truncateReadOnlyRegular truncates identity through a separately verified
// writable descriptor, preserving the caller's read-only descriptor for the
// actual lock operation.
func (f *Flock) truncateReadOnlyRegular(identity inodeKey) error {
	flag := os.O_WRONLY
	if f.flag&unix.O_NOFOLLOW != 0 {
		flag |= unix.O_NOFOLLOW
	}

	tfh, err := os.OpenFile(f.Path(), flag, f.perm)
	if err != nil {
		return err
	}

	info, err := tfh.Stat()
	if err != nil {
		closeOrDeferOpenFile(tfh, identity)
		return err
	}

	openedIdentity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		closeOrDeferOpenFile(tfh, identity)
		return err
	}

	if openedIdentity != identity {
		closeOrDeferOpenFile(tfh, openedIdentity)

		return &fs.PathError{
			Op:   "open",
			Path: f.Path(),
			Err:  errInodeChangedWhileTruncating,
		}
	}

	if err := tfh.Truncate(0); err != nil {
		closeOrDeferOpenFile(tfh, identity)
		return err
	}

	closeOrDeferOpenFile(tfh, identity)

	return nil
}

// closeOrDeferOpenFile closes fh unless closing it could release a local
// owner's fcntl record lock for identity.
func closeOrDeferOpenFile(fh *os.File, identity inodeKey) {
	if fh == nil {
		return
	}

	mu.Lock()
	defer mu.Unlock()

	l := locks[identity]
	if l.owner != nil || l.pending != nil || len(l.queue) > 0 {
		if retainedDescriptorCountLocked(identity) >= maxDeferredClosesPerInode {
			l.overflowClose = append(l.overflowClose, fh)
		} else {
			l.deferredClose = append(l.deferredClose, fh)
		}

		locks[identity] = l

		return
	}

	_ = fh.Close()
}

// openAndVerify opens the lock file when necessary and verifies that the
// descriptor still refers to the expected inode.
func (f *Flock) openAndVerify(identity inodeKey) error {
	opened := f.fh == nil

	if opened {
		if err := reserveOpenDescriptor(f, identity, true); err != nil {
			return &fs.PathError{Op: "open", Path: f.Path(), Err: err}
		}

		// Opening is deferred until after a local handoff, so first make sure
		// the path still names the inode this request waited for. The open
		// below omits create and truncate: a replacement file must not be
		// created or truncated before its identity has been verified.
		info, err := os.Stat(f.Path())
		if err != nil {
			releaseOpenDescriptor(f)
			return err
		}

		pathIdentity, err := inodeKeyFromFileInfo(info)
		if err != nil {
			releaseOpenDescriptor(f)
			return err
		}

		if pathIdentity != identity {
			releaseOpenDescriptor(f)

			return &fs.PathError{
				Op:   "open",
				Path: f.Path(),
				Err:  errInodeChangedWhileWaiting,
			}
		}

		// A caller's flags can make open(2) block, so it must not hold the
		// process-wide mutex. In particular, a read-only open of a named FIFO
		// waits for a writer.
		if err := f.setFh(f.flag &^ (os.O_CREATE | os.O_TRUNC)); err != nil {
			releaseOpenDescriptor(f)
			return err
		}
	}

	info, err := f.fh.Stat()
	if err != nil {
		mu.Lock()
		if locks[identity].owner == f {
			// The owner's descriptor carries the record lock that Unlock must
			// release. Keep it attached so the release path survives a failed
			// verification.
			releaseOpenDescriptorLocked(f)
		} else {
			// The descriptor's inode is unknown, so it cannot be attributed to
			// the expected identity's deferred-close list. Retain it until no
			// local lock remains and closing it is safe.
			deferUnknownFhLocked(f)
		}
		mu.Unlock()

		return err
	}

	openedIdentity, err := inodeKeyFromFileInfo(info)
	if err != nil {
		mu.Lock()
		if locks[identity].owner == f {
			// See above: keep the owner's descriptor attached.
			releaseOpenDescriptorLocked(f)
		} else {
			deferUnknownFhLocked(f)
		}
		mu.Unlock()

		return err
	}

	if openedIdentity != identity {
		mu.Lock()
		discardOrDeferFhLocked(f, openedIdentity)
		mu.Unlock()

		return &fs.PathError{
			Op:   "open",
			Path: f.Path(),
			Err:  errInodeChangedWhileOpening,
		}
	}

	if opened {
		mu.Lock()
		if !updateOpenReservationLocked(f, openedIdentity) {
			deferUnknownFhLocked(f)
			mu.Unlock()

			return &fs.PathError{Op: "open", Path: f.Path(), Err: errDeferredCloseLimit}
		}
		mu.Unlock()
	}

	return nil
}

// maxDeferredClosesPerInode bounds descriptors retained because closing them
// would release a local owner's fcntl record lock. A reservation is charged
// before open(2), so concurrent opens cannot pass the limit together.
const maxDeferredClosesPerInode = 16

// maxDeferredDescriptorsTotal bounds the process-wide descriptor quarantine.
// The per-inode cap protects hot lock files; the total cap also covers
// descriptors whose actual inode could not be established after an I/O error.
const maxDeferredDescriptorsTotal = 256

// errDeferredCloseLimit reports that a new descriptor was not opened because
// too many descriptors already await a safe close for a locally locked inode.
var (
	errDeferredCloseLimit = errors.New("too many descriptors pending close for a locally locked inode")

	errFileInfoUnavailable         = errors.New("file information is unavailable")
	errFileInfoNoStatT             = errors.New("file information has no syscall.Stat_t identity")
	errInodeChangedWhileOpening    = errors.New("inode for file changed while opening lock")
	errInodeChangedWhileTruncating = errors.New("inode for file changed while truncating lock")
	errInodeChangedWhileWaiting    = errors.New("inode for file changed while waiting for lock")
)

// deferredCloseLimitReached reports whether identity has a local owner or
// waiter and already retains the maximum number of deferred descriptors.
// The caller holds mu.
func deferredCloseLimitReached(identity inodeKey) bool {
	if retainedDescriptorTotalLocked() >= maxDeferredDescriptorsTotal {
		return true
	}

	return retainedDescriptorCountLocked(identity) >= maxDeferredClosesPerInode
}

func retainedDescriptorCountLocked(identity inodeKey) int {
	count := len(locks[identity].deferredClose)
	for _, reservedIdentity := range openReservations {
		if reservedIdentity == identity {
			count++
		}
	}

	return count
}

func retainedDescriptorTotalLocked() int {
	count := len(unknownDeferred) + len(openReservations)
	for _, l := range locks {
		count += len(l.deferredClose) + len(l.overflowClose)
	}

	return count
}

func hasLocalUseLocked(identity inodeKey) bool {
	l := locks[identity]
	return l.owner != nil || l.pending != nil || len(l.queue) != 0
}

func reserveOpenDescriptorLocked(f *Flock, identity inodeKey, identityKnown bool) error {
	if _, reserved := openReservations[f]; reserved {
		return nil
	}

	if retainedDescriptorTotalLocked() >= maxDeferredDescriptorsTotal ||
		(identityKnown && deferredCloseLimitReached(identity)) {
		return errDeferredCloseLimit
	}

	openReservations[f] = identity

	return nil
}

func reserveOpenDescriptor(f *Flock, identity inodeKey, identityKnown bool) error {
	mu.Lock()
	defer mu.Unlock()

	return reserveOpenDescriptorLocked(f, identity, identityKnown)
}

func releaseOpenDescriptorLocked(f *Flock) {
	delete(openReservations, f)
}

func releaseOpenDescriptor(f *Flock) {
	mu.Lock()
	releaseOpenDescriptorLocked(f)
	mu.Unlock()
}

// updateOpenReservationLocked transfers a reservation to the descriptor's
// verified identity. It returns false when that inode's budget is already full.
func updateOpenReservationLocked(f *Flock, identity inodeKey) bool {
	if _, reserved := openReservations[f]; !reserved {
		return true
	}

	delete(openReservations, f)

	if retainedDescriptorCountLocked(identity) >= maxDeferredClosesPerInode {
		return false
	}

	openReservations[f] = identity

	return true
}

// deferUnknownFhLocked retains a descriptor whose inode identity could not be
// determined. Closing it might release an unknown local record lock, so it is
// closed only once no local lock remains.
// The caller holds mu.
func deferUnknownFhLocked(f *Flock) {
	if f == nil || f.fh == nil {
		return
	}

	releaseOpenDescriptorLocked(f)
	unknownDeferred = append(unknownDeferred, f.fh)
	f.fh = nil

	closeUnknownDeferredFhLocked()
}

// closeUnknownDeferredFhLocked closes descriptors with unknown identities once
// no local fcntl lock remains.
// The caller holds mu.
func closeUnknownDeferredFhLocked() {
	if len(locks) != 0 {
		return
	}

	for _, fh := range unknownDeferred {
		_ = fh.Close()
	}

	unknownDeferred = nil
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

	releaseOpenDescriptorLocked(f)

	l := locks[identity]

	// The owner's descriptor carries the record lock that Unlock must release.
	// Keep it attached when verification fails so Unlock still has a release
	// path; only descriptors that no owner holds may be deferred.
	if l.owner == f {
		return
	}

	if l.owner != nil || l.pending != nil || len(l.queue) > 0 {
		if retainedDescriptorCountLocked(identity) >= maxDeferredClosesPerInode {
			// Keep the verified identity instead of putting the descriptor in
			// the unknown pool. This inode's overflow list is drained as soon
			// as the inode has no local users.
			l.overflowClose = append(l.overflowClose, f.fh)
		} else {
			l.deferredClose = append(l.deferredClose, f.fh)
		}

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

// closeInodeDeferredLocked releases descriptors retained for identity after
// its kernel lock has been released. l is the caller's current view of
// locks[identity] and must have no owner that could still rely on the
// descriptors. The updated view is returned and stored in the lock map when
// the inode still has local users.
// The caller holds mu.
func closeInodeDeferredLocked(identity inodeKey, l inodeLock) inodeLock {
	closeDeferredFhLocked(&l)

	for _, fh := range l.overflowClose {
		_ = fh.Close()
	}

	l.overflowClose = nil

	if l.owner == nil && l.pending == nil && len(l.queue) == 0 {
		delete(locks, identity)
		closeUnknownDeferredFhLocked()

		return l
	}

	locks[identity] = l

	return l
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
	releaseOpenDescriptorLocked(f)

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
		// The failed pending attempt owns no kernel lock. Drain descriptors
		// retained by failed probes before allowing the next waiter to open or
		// acquire the inode.
		l = closeInodeDeferredLocked(identity, l)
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
		closeInodeDeferredLocked(identity, l)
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
		//nolint:gosec // (G404) We don't need a strong random number generator for the duration of a sleep.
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

	l.owner = nil

	delete(inodes, f)

	l = closeInodeDeferredLocked(identity, l)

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

	if l.pending != nil {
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
