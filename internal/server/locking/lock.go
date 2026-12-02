package locking

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// lock is a held named lock.
type lock struct {
	waitCh    chan struct{}
	createdAt time.Time
	waiters   int
	shared    int
}

// Info describes a held named lock.
type Info struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Waiters   int       `json:"waiters"`
	Shared    int       `json:"shared"`
}

// locks is a hashmap that allows functions to check whether the operation they are about to perform
// is already in progress. If it is the channel can be used to wait for the operation to finish. If it is not, the
// function that wants to perform the operation should store its code in the hashmap.
// Note that any access to this map must be done while holding a lock.
var locks = map[string]*lock{}

// locksMutex is used to access locks safely.
var locksMutex sync.Mutex

// UnlockFunc unlocks the lock.
type UnlockFunc func()

// Lock creates a named lock to allow activities that require exclusive access to occur.
// Will block until the lock is established or the context is cancelled.
// On successfully acquiring the lock, it returns an unlock function which needs to be called to unlock the lock.
// If the context is canceled then nil will be returned.
func Lock(ctx context.Context, lockName string) (UnlockFunc, error) {
	return lockWait(ctx, lockName, false)
}

// RLock takes a named lock in shared mode, along with any other shared holder and excluding Lock.
// Shared holders don't queue behind a waiting Lock, so a holder can safely take the same lock again.
func RLock(ctx context.Context, lockName string) (UnlockFunc, error) {
	return lockWait(ctx, lockName, true)
}

// lockWait blocks until the lock is established or the context is cancelled.
func lockWait(ctx context.Context, lockName string, shared bool) (UnlockFunc, error) {
	for {
		unlock, waitCh := tryLock(lockName, true, shared)
		if unlock != nil {
			return unlock, nil
		}

		select {
		case <-waitCh:
			continue
		case <-ctx.Done():
			// Stop counting ourselves as a waiter if the lock is still the same one.
			locksMutex.Lock()
			held, ok := locks[lockName]
			if ok && held.waitCh == waitCh {
				held.waiters--
			}

			locksMutex.Unlock()

			return nil, fmt.Errorf("Failed to obtain lock %q: %w", lockName, ctx.Err())
		}
	}
}

// TryLock creates a named lock for activities that require exclusive access.
// It does not block if the lock is already held.
// If the lock is acquired successfully, it returns an unlock function that
// must be called to release the lock.
func TryLock(lockName string) (UnlockFunc, chan struct{}) {
	return tryLock(lockName, false, false)
}

// List returns the currently held locks, sorted by name.
func List() []Info {
	locksMutex.Lock()
	defer locksMutex.Unlock()

	infos := make([]Info, 0, len(locks))
	for name, held := range locks {
		infos = append(infos, Info{
			Name:      name,
			CreatedAt: held.createdAt,
			Waiters:   held.waiters,
			Shared:    held.shared,
		})
	}

	sort.Slice(infos, func(i, j int) bool {
		return infos[i].Name < infos[j].Name
	})

	return infos
}

// tryLock is TryLock with the options of registering as a waiter when the lock is already held and of sharing it.
func tryLock(lockName string, wait bool, shared bool) (UnlockFunc, chan struct{}) {
	// Get exclusive access to the map and see if there is already an operation ongoing.
	locksMutex.Lock()
	held, ok := locks[lockName]

	if shared && (!ok || held.shared > 0) {
		// Join the other shared holders, or become the first one.
		if !ok {
			held = &lock{waitCh: make(chan struct{}), createdAt: time.Now()}
			locks[lockName] = held
		}

		held.shared++
		locksMutex.Unlock()

		var once sync.Once

		return func() {
			once.Do(func() {
				locksMutex.Lock()
				defer locksMutex.Unlock()

				// The last shared holder releases the lock.
				held.shared--
				if held.shared == 0 {
					close(held.waitCh)
					delete(locks, lockName)
				}
			})
		}, held.waitCh
	}

	if !ok {
		// No ongoing operation, create a new channel to indicate our new operation.
		waitCh := make(chan struct{})
		locks[lockName] = &lock{waitCh: waitCh, createdAt: time.Now()}
		locksMutex.Unlock()

		// Return a function that will complete the operation.
		return func() {
			// Get exclusive access to the map.
			locksMutex.Lock()
			current, ok := locks[lockName]

			// Load our existing operation, skipping release if the entry
			// now belongs to another operation (repeated unlock call).
			if ok && current.waitCh == waitCh {
				// Close the channel to indicate to other waiting users
				// they can now try again to create a new operation.
				close(waitCh)

				// Remove our existing operation entry from the map.
				delete(locks, lockName)
			}

			// Release the lock now that the done channel is closed and the
			// map entry has been deleted, this will allow any waiting users
			// to try and get access to the map to create a new operation.
			locksMutex.Unlock()
		}, waitCh
	}

	// An existing operation is ongoing, lets wait for that to finish and then try
	// to get exclusive access to create a new operation again.
	if wait {
		held.waiters++
	}

	locksMutex.Unlock()

	return nil, held.waitCh
}
