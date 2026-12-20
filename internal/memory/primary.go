// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"errors"
	"sync/atomic"
)

// ErrNotPrimaryBrain reports an attempt to write what only the primary brain
// may write: the curated tier, or a consolidation pass. A replica reads the
// curated files and queues its episodic writes in the outbox instead.
var ErrNotPrimaryBrain = errors.New("memory: node is a read-only replica")

// defaultPrimary is the process-wide role every store starts with. The daemon
// sets it from the brain lease; a process that never sets it (a CLI command,
// a test) is the primary of its own database.
var defaultPrimary atomic.Value

// SetDefaultPrimaryFunc sets the process-wide primary-brain check new stores
// pick up. It is safe to call while stores are in use.
func SetDefaultPrimaryFunc(f func() bool) {
	if f == nil {
		defaultPrimary.Store((func() bool)(nil))
		return
	}
	defaultPrimary.Store(f)
}

// SetPrimaryFunc overrides the primary-brain check for this store alone.
// Without one the store follows the process-wide default.
func (s *LongTermStore) SetPrimaryFunc(f func() bool) {
	if s == nil {
		return
	}
	if f == nil {
		s.primary.Store((func() bool)(nil))
		return
	}
	s.primary.Store(f)
}

// IsDefaultPrimary reports whether the process-wide brain role currently
// permits curated writes (defaults to true when unset).
func IsDefaultPrimary() bool {
	if f, _ := defaultPrimary.Load().(func() bool); f != nil {
		return f()
	}
	return true
}

// isPrimary reports whether this node may write the event chain directly. A
// store nobody configured is the primary.
func (s *LongTermStore) isPrimary() bool {
	if s == nil {
		return true
	}
	if f, _ := s.primary.Load().(func() bool); f != nil {
		return f()
	}
	if f, _ := defaultPrimary.Load().(func() bool); f != nil {
		return f()
	}
	return true
}
