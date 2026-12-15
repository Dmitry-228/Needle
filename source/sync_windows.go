package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type diskIndex struct {
	db       *sqliteDB
	cancel   func() bool
	progress func(int)
	count    int
	marker   int64
}

func scopePath(root indexRoot, path string) (string, bool) {
	rel, err := filepath.Rel(root.Path, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	path = filepath.Join(root.Path, rel)
	if rel == "." {
		return root.Path, true
	}
	if !root.Apps {
		for _, part := range strings.Split(rel, `\`) {
			if excludedDirectory(part) {
				return "", false
			}
		}
		if indexDir != "" {
			rel, err := filepath.Rel(indexDir, path)
			if err == nil && filepath.IsLocal(rel) {
				return "", false
			}
		}
	}
	return path, true
}

func (idx *diskIndex) nextMarker() int64 {
	idx.marker = max(idx.marker+1, time.Now().UnixNano())
	return idx.marker
}

func (idx *diskIndex) rebuild(root indexRoot, cp checkpoint) error {
	idx.count = 0
	return idx.db.transaction(func() error {
		if err := idx.db.rows("DELETE FROM entries WHERE scope=?", nil, root.Path); err != nil {
			return err
		}
		if err := idx.visitDirectory(root, root.Path, true); err != nil {
			return err
		}
		if idx.cancel() {
			return errCanceled
		}
		return saveCheckpoint(idx.db, root, cp)
	})
}

func (idx *diskIndex) nodeKind(root indexRoot, path string) (kind string, err error) {
	err = idx.db.rows("SELECT kind FROM entries WHERE scope=? AND path=?", func(row sqliteRow) bool {
		kind = row.text(0)
		return false
	}, root.Path, path)
	return
}

func isDirectoryKind(kind string) bool { return kind == "dir" || kind == "folder" }

const putNode = `INSERT INTO entries(scope,path,parent,kind,name,seen)
VALUES(?,?,?,?,?,?) ON CONFLICT(scope,path) DO UPDATE SET kind=excluded.kind,name=excluded.name,seen=excluded.seen`

func (idx *diskIndex) visitDirectory(root indexRoot, path string, fresh bool) error {
	if idx.cancel() {
		return errCanceled
	}
	stamp, _, err := directoryInfo(path, false)
	if err != nil {
		if path != root.Path && (os.IsNotExist(err) || os.IsPermission(err)) {
			return removeTree(idx.db, root.Path, path)
		}
		return err
	}
	fd, err := os.Open(path)
	if err != nil {
		if path != root.Path && (os.IsNotExist(err) || os.IsPermission(err)) {
			return removeTree(idx.db, root.Path, path)
		}
		return err
	}
	defer fd.Close()
	if path == root.Path {
		if err := idx.db.rows(putNode, nil, root.Path, path, "", "dir", "", int64(0)); err != nil {
			return err
		}
	}
	marker := idx.nextMarker()
	for {
		items, readErr := fd.ReadDir(128)
		for _, entry := range items {
			if idx.cancel() {
				return errCanceled
			}
			child := filepath.Join(path, entry.Name())
			if root.Apps && skipApp(child, entry) || !root.Apps && skipEntry(child, entry) {
				continue
			}
			kind := kindOf(child, entry.IsDir(), root.Apps)
			if kind == "" {
				continue
			}
			old := ""
			if !fresh {
				old, err = idx.nodeKind(root, child)
				if err != nil {
					return err
				}
				if isDirectoryKind(old) && !isDirectoryKind(kind) {
					if err := removeTree(idx.db, root.Path, child); err != nil {
						return err
					}
				}
			}
			if err := idx.db.rows(putNode, nil, root.Path, child, path, kind,
				strings.ToLower(cleanName(kind, child)), marker); err != nil {
				return err
			}
			idx.count++
			if idx.progress != nil && idx.count%4000 == 0 {
				idx.progress(idx.count)
			}
			if isDirectoryKind(kind) && !isDirectoryKind(old) {
				if err := idx.visitDirectory(root, child, true); err != nil {
					return err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if path != root.Path && (os.IsNotExist(readErr) || os.IsPermission(readErr)) {
				return removeTree(idx.db, root.Path, path)
			}
			return readErr
		}
	}
	if !fresh {
		for {
			var missing []string
			err := idx.db.rows("SELECT path FROM entries WHERE scope=? AND parent=? AND seen<>? LIMIT 64", func(row sqliteRow) bool {
				missing = append(missing, row.text(0))
				return true
			}, root.Path, path, marker)
			if err != nil {
				return err
			}
			if len(missing) == 0 {
				break
			}
			for _, child := range missing {
				if err := removeTree(idx.db, root.Path, child); err != nil {
					return err
				}
			}
		}
	}
	// Store the stamp from before enumeration so concurrent modifications still
	// show up in the next recovery pass even if the notification is lost.
	return idx.db.rows("UPDATE entries SET written=?,changed=? WHERE scope=? AND path=?", nil,
		stamp.written, stamp.changed, root.Path, path)
}

func (idx *diskIndex) reconcile(root indexRoot, path string) error {
	if idx.cancel() {
		return errCanceled
	}
	_, current, err := directoryInfo(path, true)
	if os.IsNotExist(err) || os.IsPermission(err) {
		if path == root.Path {
			return err
		}
		return removeTree(idx.db, root.Path, path)
	}
	if err != nil {
		return err
	}
	current, ok := scopePath(root, current)
	if !ok {
		return nil
	}
	kind, err := idx.nodeKind(root, current)
	if err != nil {
		return err
	}
	if kind == "" {
		// Nested notifications can arrive before their directory is known.
		// Reconcile the closest indexed ancestor to publish the complete subtree.
		return idx.reconcile(root, filepath.Dir(current))
	}
	return idx.visitDirectory(root, current, false)
}

// Without a journal cursor, compare directory metadata only. File entries are
// enumerated for directories whose metadata changed, or whose stamps are unreliable.
func (idx *diskIndex) recoverDirectories(root indexRoot, force bool) error {
	type storedDirectory struct {
		path  string
		stamp directoryStamp
	}
	cursor := ""
	for {
		if idx.cancel() {
			return errCanceled
		}
		var batch []storedDirectory
		err := idx.db.rows(`SELECT path,written,changed FROM entries WHERE scope=?
AND kind IN ('dir','folder') AND path>? ORDER BY path LIMIT 128`, func(row sqliteRow) bool {
			batch = append(batch, storedDirectory{row.text(0), directoryStamp{row.integer(1), row.integer(2)}})
			return true
		}, root.Path, cursor)
		if err != nil || len(batch) == 0 {
			return err
		}
		cursor = batch[len(batch)-1].path
		var dirty []string
		for _, dir := range batch {
			if idx.cancel() {
				return errCanceled
			}
			stamp, _, err := directoryInfo(dir.path, false)
			if err != nil && !os.IsNotExist(err) && !os.IsPermission(err) {
				return err
			}
			if force || err != nil || stamp != dir.stamp {
				dirty = append(dirty, dir.path)
			}
		}
		if len(dirty) != 0 {
			if err := idx.reconcilePaths(root, dirty); err != nil {
				return err
			}
		}
	}
}

func (idx *diskIndex) reconcilePaths(root indexRoot, paths []string) error {
	return idx.db.transaction(func() error {
		for _, path := range paths {
			if err := idx.reconcile(root, path); err != nil {
				return err
			}
		}
		if idx.cancel() {
			return errCanceled
		}
		return nil
	})
}

func (idx *diskIndex) replay(root indexRoot, journal *usnJournal, info journalInfo, cp checkpoint) error {
	if !info.covers(cp) {
		return errJournalGap
	}
	if cp.cursor == info.next {
		return nil
	}
	buffer := make([]byte, 128*1024)
	for cp.cursor < info.next {
		if idx.cancel() {
			return errCanceled
		}
		n, err := journal.read(cp.journal, cp.cursor, buffer)
		if err != nil {
			return err
		}
		next, parents, err := journalParents(buffer[:n])
		if err != nil || next <= cp.cursor {
			return errJournalGap
		}
		paths := make([]string, 0, len(parents))
		for id := range parents {
			if idx.cancel() {
				return errCanceled
			}
			path, err := journal.parentPath(id)
			if err != nil {
				return err
			}
			if path == "" {
				continue
			}
			if path, ok := scopePath(root, path); ok {
				paths = append(paths, path)
			}
		}
		cp.cursor = next
		if err := idx.db.transaction(func() error {
			for _, path := range paths {
				if err := idx.reconcile(root, path); err != nil {
					return err
				}
			}
			if idx.cancel() {
				return errCanceled
			}
			return saveCheckpoint(idx.db, root, cp)
		}); err != nil {
			return err
		}
	}
	return nil
}
