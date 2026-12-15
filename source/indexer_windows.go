package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type rootWatch struct {
	root     indexRoot
	volume   volumeInfo
	journal  *usnJournal
	replayed time.Time
	watching atomic.Bool
	mu       sync.Mutex
	parents  map[string]struct{}
	lost     bool
}

func (w *rootWatch) take() (paths []string, lost bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for path := range w.parents {
		paths = append(paths, path)
	}
	lost = w.lost
	w.parents, w.lost = nil, false
	sort.Strings(paths)
	return
}

func (w *rootWatch) record(path string, lost bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if lost || len(w.parents) >= 512 {
		w.lost = true
		w.parents = nil
	} else if !w.lost {
		if w.parents == nil {
			w.parents = make(map[string]struct{})
		}
		w.parents[path] = struct{}{}
	}
}

type indexService struct {
	path       string
	appsLegacy string
	fileLegacy string
	gate       sync.RWMutex // only exclusive when replacing a corrupt database
	ready      atomic.Bool
	active     atomic.Bool
	failedDB   atomic.Bool
	refresh    atomic.Bool
	wakeup     chan struct{}
	stop       chan struct{}
	done       chan struct{}
	watchStop  uintptr
	watchers   sync.WaitGroup
	roots      []*rootWatch
}

func startIndexer(path, apps, files string) *indexService {
	s := &indexService{
		path: path, appsLegacy: apps, fileLegacy: files,
		wakeup: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
		watchStop: call(kernel32, "CreateEventW", 0, 1, 0, 0),
	}
	go s.run()
	return s
}

func (s *indexService) close() {
	close(s.stop)
	if s.watchStop != 0 {
		call(kernel32, "SetEvent", s.watchStop)
	}
	<-s.done
	s.watchers.Wait()
	if s.watchStop != 0 {
		call(kernel32, "CloseHandle", s.watchStop)
	}
}

func (s *indexService) canceled() bool {
	select {
	case <-s.stop:
		return true
	default:
		return shutdown.Load()
	}
}

func (s *indexService) wake() {
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}

func (s *indexService) requestRefresh() {
	s.refresh.Store(true)
	s.wake()
}

func (s *indexService) watch(w *rootWatch) {
	if s.watchStop == 0 {
		return
	}
	ready := make(chan bool, 1)
	s.watchers.Add(1)
	go func() {
		defer s.watchers.Done()
		defer w.watching.Store(false)
		watchDirectory(w.root.Path, s.watchStop, func(ok bool) {
			w.watching.Store(ok)
			ready <- ok
		}, func(path string, lost bool) {
			if !lost {
				parent := filepath.Dir(path)
				var ok bool
				path, ok = scopePath(w.root, parent)
				if !ok {
					return
				}
			}
			w.record(path, lost)
			s.wake()
		})
	}()
	select {
	case <-ready:
	case <-s.stop:
	}
}

func (s *indexService) loadRoots() {
	for _, root := range append(appRoots(), fixedRoots()...) {
		known := false
		for _, w := range s.roots {
			if w.root.Path == root.Path {
				known = true
				break
			}
		}
		if !known {
			w := &rootWatch{root: root, volume: volumeFor(root.Path)}
			s.roots = append(s.roots, w)
		}
	}
}

func corruption(err error) bool {
	var e sqliteError
	return errors.As(err, &e) && (e.code&255 == 11 || e.code&255 == 26)
}

func (s *indexService) open(replace bool) (*sqliteDB, error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	s.ready.Store(false)
	s.active.Store(false)
	// SQLite owns these three files; no readers or writers are open here.
	if replace {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(s.path + suffix); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	db, err := openSQLite(s.path, true)
	if err != nil {
		return nil, err
	}
	err = initializeStore(db)
	if err != nil {
		db.close()
		return nil, err
	}
	s.ready.Store(true)
	if err := s.markActive(db); err != nil {
		s.ready.Store(false)
		db.close()
		return nil, err
	}
	return db, nil
}

func (s *indexService) markActive(db *sqliteDB) error {
	found := false
	err := db.rows("SELECT 1 FROM roots WHERE apps=0 AND online=1 LIMIT 1", func(sqliteRow) bool {
		found = true
		return false
	})
	if err == nil {
		s.active.Store(found)
		indexed.Store(found || exists(s.fileLegacy))
	}
	return err
}

func (s *indexService) search(q string, limit int, canceled func() bool) ([]result, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	if !s.ready.Load() {
		return searchIndexes([]string{s.appsLegacy, s.fileLegacy}, q, limit, canceled)
	}
	db, err := openSQLite(s.path, false)
	if err == nil {
		defer db.close()
		var rows []result
		rows, err = searchStore(db, q, limit, canceled)
		if err == nil && !s.active.Load() {
			old, err := searchIndexes([]string{s.appsLegacy, s.fileLegacy}, q, limit, canceled)
			for _, row := range old {
				rows = insertResult(rows, row, limit)
			}
			return rows, err
		}
		if !corruption(err) {
			return rows, err
		}
	}
	if corruption(err) {
		s.failedDB.Store(true)
		s.wake()
	}
	return nil, err
}

func (s *indexService) run() {
	defer close(s.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	thread := call(kernel32, "GetCurrentThread")
	if call(kernel32, "SetThreadPriority", thread, 0x00010000) != 0 {
		defer call(kernel32, "SetThreadPriority", thread, 0x00020000)
	}
	db, err := s.open(false)
	if corruption(err) {
		db, err = s.open(true)
	}
	if err != nil {
		indexStatus.Store("Не удалось открыть индекс")
		post(wmIndex)
	}
	defer func() {
		if db != nil {
			db.close()
		}
		for _, w := range s.roots {
			if w.journal != nil {
				w.journal.close()
			}
		}
	}()

	if db != nil {
		s.update(db, true, false)
	}
	retry := time.NewTicker(5 * time.Minute)
	defer retry.Stop()
	for !s.canceled() {
		retryOnly := false
		select {
		case <-s.stop:
			return
		case <-retry.C:
			retryOnly = true
		case <-s.wakeup:
			timer := time.NewTimer(300 * time.Millisecond)
			select {
			case <-timer.C:
			case <-s.stop:
				timer.Stop()
				return
			}
		}
		refresh := s.refresh.Swap(false)
		corrupt := s.failedDB.Swap(false)
		if corrupt || db == nil && refresh {
			if db != nil {
				db.close()
			}
			db, err = s.open(corrupt)
			if err != nil {
				indexStatus.Store("Не удалось восстановить индекс")
				post(wmIndex)
				continue
			}
			refresh = true
		}
		if db != nil {
			s.update(db, refresh, retryOnly && !refresh)
		}
	}
}

func (s *indexService) update(db *sqliteDB, recovery, retryOnly bool) {
	if recovery {
		scanning.Store(true)
		scanCount.Store(0)
		post(wmIndex)
		s.loadRoots()
		defer func() {
			scanning.Store(false)
			post(wmIndex)
		}()
	}
	interrupt := db.interruptible(s.canceled)
	defer interrupt()
	idx := diskIndex{db: db, cancel: s.canceled}
	var failed bool
	if recovery {
		idx.progress = func(count int) { scanCount.Store(int64(count)); post(wmIndex) }
		if err := s.markMissing(db); err != nil {
			failed = true
			if corruption(err) {
				s.failedDB.Store(true)
				s.wake()
				return
			}
		}
	}
	for _, w := range s.roots {
		if s.canceled() {
			return
		}
		if !exists(w.root.Path) {
			continue
		}
		if recovery && !w.watching.Load() {
			s.watch(w)
		}
		// Copy only the pending paths. New notifications remain queued while
		// a transaction is writing its snapshot.
		paths, lost := w.take()
		if retryOnly && !w.watching.Load() {
			s.watch(w)
			lost = lost || w.watching.Load() || w.volume.reliableStamps()
		}
		var err error
		switch {
		case recovery || lost:
			err = idx.recover(w)
			if err == nil && len(paths) != 0 {
				err = idx.reconcilePaths(w.root, paths)
			}
			if err == nil {
				err = db.rows("UPDATE roots SET online=1 WHERE scope=? AND online=0", nil, w.root.Path)
			}
		case len(paths) != 0:
			err = idx.updatePaths(w, paths)
		default:
			continue
		}
		if err == nil {
			err = s.markActive(db)
			post(wmPublished)
		}
		if err != nil && !s.canceled() {
			failed = true
			w.record("", true)
			if corruption(err) {
				s.failedDB.Store(true)
				s.wake()
				return
			}
		}
	}
	if failed {
		indexStatus.Store("Часть индекса не удалось обновить")
	} else {
		indexStatus.Store("")
	}
	if recovery && !s.canceled() {
		// Keep large initial transactions from leaving an oversized WAL.
		_ = db.exec("PRAGMA journal_size_limit=8388608; PRAGMA wal_checkpoint(PASSIVE);")
	}
}

func (s *indexService) markMissing(db *sqliteDB) error {
	var missing []string
	err := db.rows("SELECT scope FROM roots WHERE online=1", func(row sqliteRow) bool {
		scope := row.text(0)
		for _, w := range s.roots {
			if w.root.Path == scope && exists(scope) {
				return true
			}
		}
		missing = append(missing, scope)
		return true
	})
	if err != nil || len(missing) == 0 {
		return err
	}
	return db.transaction(func() error {
		for _, scope := range missing {
			if err := db.rows("UPDATE roots SET online=0 WHERE scope=?", nil, scope); err != nil {
				return err
			}
		}
		return s.markActive(db)
	})
}

func (idx *diskIndex) recover(w *rootWatch) error {
	w.replayed = time.Now()
	w.volume = volumeFor(w.root.Path)
	saved, exists, err := readCheckpoint(idx.db, w.root.Path)
	if err != nil {
		return err
	}
	var info journalInfo
	if w.journal != nil {
		w.journal.close()
		w.journal = nil
	}
	if !w.root.Apps {
		w.journal, info, _ = openJournal(w.volume)
	}
	next := checkpoint{volume: w.volume.id}
	if w.journal != nil {
		next.journal, next.cursor = info.id, info.next
	}
	switch {
	case !exists || saved.volume != next.volume:
		err = idx.rebuild(w.root, next)
	case w.journal != nil && info.covers(saved):
		return idx.replayOrRecover(w, info, saved)
	default:
		// A replaced or wrapped journal invalidates its cursor. Directory
		// metadata can still recover the affected paths on NTFS and ReFS.
		err = idx.recoverDirectories(w.root, !w.volume.reliableStamps())
		if err == nil {
			err = idx.db.transaction(func() error { return saveCheckpoint(idx.db, w.root, next) })
		}
	}
	if err != nil || w.journal == nil {
		return err
	}
	info, err = w.journal.info()
	if err != nil {
		return err
	}
	return idx.replayOrRecover(w, info, next)
}

func (idx *diskIndex) replayOrRecover(w *rootWatch, info journalInfo, cp checkpoint) error {
	err := idx.replay(w.root, w.journal, info, cp)
	if err == nil || idx.cancel() || corruption(err) {
		return err
	}
	// The journal can wrap between Query and Read, or a parent ID may not be
	// resolvable with this user's permissions. Fall back to the directory checkpoint.
	w.journal.close()
	w.journal = nil
	if err := idx.recoverDirectories(w.root, !w.volume.reliableStamps()); err != nil {
		return err
	}
	return idx.db.transaction(func() error {
		return saveCheckpoint(idx.db, w.root, checkpoint{volume: w.volume.id})
	})
}

func (idx *diskIndex) updatePaths(w *rootWatch, paths []string) error {
	cp, exists, err := readCheckpoint(idx.db, w.root.Path)
	if err != nil {
		return err
	}
	if !exists {
		return idx.recover(w)
	}
	if w.journal != nil && time.Since(w.replayed) >= 30*time.Second {
		w.replayed = time.Now()
		info, err := w.journal.info()
		if err != nil || !info.covers(cp) {
			if err := idx.recover(w); err != nil {
				return err
			}
		} else if err := idx.replayOrRecover(w, info, cp); err != nil {
			return err
		}
	}
	return idx.reconcilePaths(w.root, paths)
}
