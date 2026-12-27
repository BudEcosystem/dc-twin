package engine

import "sync"

// stateLock is the engine's lock. Taking it for writing says that the state may have changed, so
// the next tick derives again: what writes does not have to say so, and cannot forget to. The two
// holds that write nothing derive reads say that instead (TestQuietHoldsWriteNoState): a logged
// read, which a polling stack makes hundreds of a second, and the clock's own step.
type stateLock struct {
	rw      sync.RWMutex
	written bool // whether the state may have changed since the last tick derived; under rw
}

func (l *stateLock) Lock() {
	l.rw.Lock()
	l.written = true
}

// LockQuietly is Lock for a hold that writes nothing derive reads.
func (l *stateLock) LockQuietly() { l.rw.Lock() }

func (l *stateLock) Unlock()  { l.rw.Unlock() }
func (l *stateLock) RLock()   { l.rw.RLock() }
func (l *stateLock) RUnlock() { l.rw.RUnlock() }
