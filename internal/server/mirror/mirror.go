// Package mirror keeps a persistent copy of files that are written to a local directory.
package mirror

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/utils/inotify"

	"github.com/lxc/incus/v7/shared/logger"
)

// Mirror replicates the files of a local directory into a persistent directory.
type Mirror struct {
	local      string
	persistent string
	filter     func(name string) bool
	logger     logger.Logger

	mu      sync.Mutex
	pending map[string]struct{}
	timer   *time.Timer
	watcher *inotify.Watcher
	exited  chan struct{}

	syncMu sync.Mutex
}

// Delay between the first change and its replication.
const delay = 500 * time.Millisecond

var (
	mirrorsMu sync.Mutex
	mirrors   = map[string]*Mirror{}
	held      = map[string]struct{}{}
)

// Hold makes the mirrors started under prefix skip their initial sync and stay paused until resumed.
func Hold(prefix string) {
	mirrorsMu.Lock()
	defer mirrorsMu.Unlock()

	held[prefix] = struct{}{}
}

// Release ends the effect of Hold on new mirrors, those already started stay paused.
func Release(prefix string) {
	mirrorsMu.Lock()
	defer mirrorsMu.Unlock()

	delete(held, prefix)
}

// Start replicates the files of local matching filter into persistent, syncing them all first.
func Start(local string, persistent string, filter func(name string) bool) error {
	mirrorsMu.Lock()

	_, ok := mirrors[local]
	if ok {
		mirrorsMu.Unlock()
		return nil
	}

	m := &Mirror{
		local:      local,
		persistent: persistent,
		filter:     filter,
		logger:     logger.AddContext(logger.Ctx{"local": local, "persistent": persistent}),
		pending:    map[string]struct{}{},
	}

	// Leave the persistent directory alone while held.
	for prefix := range held {
		if local == prefix || strings.HasPrefix(local, prefix+"/") {
			mirrors[local] = m
			mirrorsMu.Unlock()

			return nil
		}
	}

	// Watch first so that a Stop during the initial sync finds a complete mirror.
	err := m.watch()
	if err != nil {
		mirrorsMu.Unlock()
		return err
	}

	// Register with the sync lock held so that the initial sync comes first without holding up other mirrors.
	m.syncMu.Lock()
	mirrors[local] = m
	mirrorsMu.Unlock()

	// The local directory was just seeded, so don't treat missing files as deletions.
	err = m.syncAllLocked(false)
	m.syncMu.Unlock()
	if err != nil {
		mirrorsMu.Lock()
		if mirrors[local] == m {
			delete(mirrors, local)
		}

		mirrorsMu.Unlock()

		m.unwatch()

		return err
	}

	return nil
}

// Stop ends the replication of local after a final sync of its files.
func Stop(local string) error {
	mirrorsMu.Lock()
	m, ok := mirrors[local]
	delete(mirrors, local)
	mirrorsMu.Unlock()

	if !ok {
		return nil
	}

	m.unwatch()

	return m.syncAll(true)
}

// Discard stops replicating every mirror whose local directory is under prefix, without a final sync.
func Discard(prefix string) {
	for _, m := range find(prefix) {
		mirrorsMu.Lock()
		delete(mirrors, m.local)
		mirrorsMu.Unlock()

		m.unwatch()
	}
}

// Active returns whether local is being replicated.
func Active(local string) bool {
	mirrorsMu.Lock()
	defer mirrorsMu.Unlock()

	_, ok := mirrors[local]

	return ok
}

// Flush syncs the files of every mirror whose local directory is under prefix.
func Flush(prefix string) error {
	for _, m := range find(prefix) {
		err := m.syncAll(true)
		if err != nil {
			return err
		}
	}

	return nil
}

// Pause syncs and stops watching every mirror whose local directory is under prefix.
func Pause(prefix string) error {
	for _, m := range find(prefix) {
		m.unwatch()

		err := m.syncAll(true)
		if err != nil {
			return err
		}
	}

	return nil
}

// Resume syncs and restarts watching every paused mirror whose local directory is under prefix.
func Resume(prefix string) error {
	for _, m := range find(prefix) {
		err := m.syncAll(true)
		if err != nil {
			return err
		}

		err = m.watch()
		if err != nil {
			return err
		}
	}

	return nil
}

func find(prefix string) []*Mirror {
	mirrorsMu.Lock()
	defer mirrorsMu.Unlock()

	found := []*Mirror{}
	for local, m := range mirrors {
		if local == prefix || strings.HasPrefix(local, prefix+"/") {
			found = append(found, m)
		}
	}

	return found
}

func (m *Mirror) watch() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.watcher != nil {
		return nil
	}

	watcher, err := inotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("Failed creating watcher: %w", err)
	}

	err = watcher.AddWatch(m.local, inotify.InCloseWrite|inotify.InModify|inotify.InMovedTo|inotify.InMovedFrom|inotify.InDelete)
	if err != nil {
		_ = watcher.Close()
		return fmt.Errorf("Failed watching %q: %w", m.local, err)
	}

	m.watcher = watcher
	m.exited = make(chan struct{})

	go m.handleEvents(watcher, m.exited)

	return nil
}

func (m *Mirror) unwatch() {
	m.mu.Lock()
	watcher := m.watcher
	exited := m.exited
	m.watcher = nil

	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}

	m.mu.Unlock()

	if watcher == nil {
		return
	}

	_ = watcher.Close()
	<-exited
}

func (m *Mirror) handleEvents(watcher *inotify.Watcher, exited chan struct{}) {
	defer close(exited)

	for {
		select {
		case event, ok := <-watcher.Event:
			if !ok {
				return
			}

			name := filepath.Base(event.Name)
			if !m.filter(name) {
				continue
			}

			m.mu.Lock()
			m.pending[name] = struct{}{}
			if m.timer == nil {
				m.timer = time.AfterFunc(delay, m.syncPending)
			}

			m.mu.Unlock()

		case err, ok := <-watcher.Error:
			if !ok {
				return
			}

			m.logger.Warn("Mirror watcher error", logger.Ctx{"err": err})
		}
	}
}

func (m *Mirror) syncPending() {
	m.mu.Lock()
	pending := m.pending
	m.pending = map[string]struct{}{}
	m.timer = nil
	m.mu.Unlock()

	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	local, persistent, err := m.roots()
	if err != nil {
		m.logger.Warn("Failed mirroring files", logger.Ctx{"err": err})
		return
	}

	defer func() {
		_ = local.Close()
		_ = persistent.Close()
	}()

	for name := range pending {
		// Deletions only replicate on the final sync, a vanished copy must not take the persistent file with it.
		_, err := local.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		err = syncFile(local, persistent, name)
		if err != nil {
			m.logger.Warn("Failed mirroring file", logger.Ctx{"name": name, "err": err})
		}
	}
}

// syncAll replicates every matching local file, removing persistent files missing locally when prune is set.
func (m *Mirror) syncAll(prune bool) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	return m.syncAllLocked(prune)
}

// syncAllLocked is syncAll for callers holding syncMu.
func (m *Mirror) syncAllLocked(prune bool) error {
	m.mu.Lock()
	m.pending = map[string]struct{}{}
	m.mu.Unlock()

	local, persistent, err := m.roots()
	if err != nil {
		return err
	}

	defer func() {
		_ = local.Close()
		_ = persistent.Close()
	}()

	localNames, err := listRegular(local, m.filter)
	if err != nil {
		return err
	}

	for _, name := range localNames {
		err := syncFile(local, persistent, name)
		if err != nil {
			return err
		}
	}

	if !prune {
		return nil
	}

	persistentNames, err := listRegular(persistent, m.filter)
	if err != nil {
		return err
	}

	for _, name := range persistentNames {
		_, err := local.Lstat(name)
		if err == nil {
			continue
		}

		err = syncFile(local, persistent, name)
		if err != nil {
			return err
		}
	}

	return nil
}

// roots opens the local and persistent directories, confining every file operation to them.
func (m *Mirror) roots() (*os.Root, *os.Root, error) {
	local, err := os.OpenRoot(m.local)
	if err != nil {
		return nil, nil, err
	}

	persistent, err := os.OpenRoot(m.persistent)
	if err != nil {
		_ = local.Close()
		return nil, nil, err
	}

	return local, persistent, nil
}

// syncFile replicates a single file, removing the persistent copy if it's gone locally.
func syncFile(local *os.Root, persistent *os.Root, name string) error {
	fi, err := local.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		err = persistent.Remove(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		return nil
	}

	if err != nil {
		return err
	}

	if !fi.Mode().IsRegular() {
		return nil
	}

	_, err = copyFile(local, name, persistent, name, -1)

	return err
}
