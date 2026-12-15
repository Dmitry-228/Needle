package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T, path string) *sqliteDB {
	t.Helper()
	db, err := openSQLite(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := initializeStore(db); err != nil {
		db.close()
		t.Fatal(err)
	}
	return db
}

func putTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func requireSearch(t *testing.T, db *sqliteDB, query string, paths ...string) {
	t.Helper()
	rows, err := searchStore(db, query, maxLocal, neverCancel)
	if err != nil || len(rows) != len(paths) {
		t.Fatalf("%q: got %v, %v; want %v", query, rows, err, paths)
	}
	for i, path := range paths {
		if rows[i].Path != path {
			t.Fatalf("%q: got %q; want %q", query, rows[i].Path, path)
		}
	}
}

func TestPersistentIndexUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "needle.db")
	root := indexRoot{Path: t.TempDir()}
	docs := filepath.Join(root.Path, "Projects")
	original := filepath.Join(docs, "Подробный отчёт.docx")
	untouched := filepath.Join(root.Path, "Untouched", "reference.txt")
	putTestFile(t, original)
	putTestFile(t, untouched)
	cp := checkpoint{volume: "test-volume", journal: 17, cursor: 9}
	db := testStore(t, path)
	idx := diskIndex{db: db, cancel: neverCancel}
	if err := idx.rebuild(root, cp); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "отчёт подр", original)
	requireSearch(t, db, "gjlh", original)
	requireSearch(t, db, "по", original)
	requireSearch(t, db, `Projects\Подробный`, original)
	db.close()

	db = testStore(t, path)
	defer db.close()
	idx.db = db
	saved, ok, err := readCheckpoint(db, root.Path)
	if err != nil || !ok || saved != cp {
		t.Fatalf("checkpoint got %+v, %v, %v", saved, ok, err)
	}
	requireSearch(t, db, "отчёт", original)

	changed := filepath.Join(docs, "Budget.Needle.txt")
	if err := os.Rename(original, changed); err != nil {
		t.Fatal(err)
	}
	added := filepath.Join(docs, "Another new.txt")
	putTestFile(t, added)
	if err := idx.recoverDirectories(root, false); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "отчёт")
	requireSearch(t, db, "dget nee", changed)
	requireSearch(t, db, "another", added)
	requireSearch(t, db, "reference", untouched)

	archive := filepath.Join(root.Path, "Archive")
	if err := os.Rename(docs, archive); err != nil {
		t.Fatal(err)
	}
	if err := idx.reconcilePaths(root, []string{root.Path}); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "budget", filepath.Join(archive, filepath.Base(changed)))
	requireSearch(t, db, `Projects\Budget`)
	if err := os.Remove(filepath.Join(archive, filepath.Base(changed))); err != nil {
		t.Fatal(err)
	}
	if err := idx.reconcilePaths(root, []string{archive}); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "budget")
	requireSearch(t, db, "another", filepath.Join(archive, filepath.Base(added)))

	// Model a volume that reports the same timestamp for successive changes.
	coarse := filepath.Join(archive, "CoarseVolumeDocument.txt")
	putTestFile(t, coarse)
	stamp, _, err := directoryInfo(archive, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.rows("UPDATE entries SET written=?,changed=? WHERE scope=? AND path=?", nil,
		stamp.written, stamp.changed, root.Path, archive); err != nil {
		t.Fatal(err)
	}
	if err := idx.recoverDirectories(root, true); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "coarsevolume", coarse)
}

func TestSearchDuringUpdateAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "needle.db")
	writer := testStore(t, path)
	defer writer.close()
	root := indexRoot{Path: t.TempDir()}
	original := filepath.Join(root.Path, "Fixture.txt")
	putTestFile(t, original)
	idx := diskIndex{db: writer, cancel: neverCancel}
	if err := idx.rebuild(root, checkpoint{}); err != nil {
		t.Fatal(err)
	}
	reader, err := openSQLite(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.close()
	err = writer.transaction(func() error {
		if err := removeTree(writer, root.Path, original); err != nil {
			return err
		}
		requireSearch(t, reader, "fixture", original)
		return errCanceled
	})
	if !errors.Is(err, errCanceled) {
		t.Fatalf("expected rollback, got %v", err)
	}
	requireSearch(t, reader, "fixture", original)

	idx.cancel = func() bool { return true }
	if err := idx.rebuild(root, checkpoint{cursor: 10}); !errors.Is(err, errCanceled) {
		t.Fatalf("expected canceled rebuild, got %v", err)
	}
	requireSearch(t, reader, "fixture", original)
}

func TestCorruptIndexRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "needle.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("damaged index", 100)), 0600); err != nil {
		t.Fatal(err)
	}
	s := indexService{path: path}
	if db, err := s.open(false); !corruption(err) {
		if db != nil {
			db.close()
		}
		t.Fatalf("expected corruption, got %v", err)
	}
	db, err := s.open(true)
	if err != nil {
		t.Fatal(err)
	}
	db.close()
}

func TestProcessExitDuringTransaction(t *testing.T) {
	const crashDB = "NEEDLE_TEST_CRASH_DB"
	if path := os.Getenv(crashDB); path != "" {
		db := testStore(t, path)
		if err := db.exec("BEGIN IMMEDIATE; DELETE FROM entries;"); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "needle.db")
	root := indexRoot{Path: t.TempDir()}
	original := filepath.Join(root.Path, "Durable.txt")
	putTestFile(t, original)
	db := testStore(t, path)
	idx := diskIndex{db: db, cancel: neverCancel}
	if err := idx.rebuild(root, checkpoint{}); err != nil {
		t.Fatal(err)
	}
	db.close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessExitDuringTransaction$")
	cmd.Env = append(os.Environ(), crashDB+"="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	db = testStore(t, path)
	defer db.close()
	requireSearch(t, db, "durable", original)
}

func TestDirectoryNotifications(t *testing.T) {
	root := t.TempDir()
	stop := call(kernel32, "CreateEventW", 0, 1, 0, 0)
	if stop == 0 {
		t.Fatal("could not create stop event")
	}
	done := make(chan struct{})
	ready := make(chan bool, 1)
	events := make(chan string, 64)
	go func() {
		defer close(done)
		watchDirectory(root, stop, func(ok bool) { ready <- ok }, func(path string, lost bool) {
			if lost {
				path = "overflow"
			}
			select {
			case events <- path:
			default:
			}
		})
	}()
	defer func() {
		call(kernel32, "SetEvent", stop)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("overlapped notification did not cancel")
		}
		call(kernel32, "CloseHandle", stop)
	}()
	if !<-ready {
		t.Fatal("could not start directory watch")
	}
	expect := func(path string) {
		t.Helper()
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		for {
			select {
			case got := <-events:
				if got == path {
					return
				}
				if got == "overflow" {
					t.Fatal("notification unexpectedly overflowed")
				}
			case <-timer.C:
				t.Fatalf("missing notification for %s", path)
			}
		}
	}
	first := filepath.Join(root, "first.txt")
	second := filepath.Join(root, "second.txt")
	putTestFile(t, first)
	expect(first)
	if err := os.Rename(first, second); err != nil {
		t.Fatal(err)
	}
	expect(first)
	expect(second)
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	expect(second)
}

func TestJournalCheckpointAndRecords(t *testing.T) {
	j := journalInfo{id: 5, first: 20, next: 80, lowest: 30}
	if !j.covers(checkpoint{journal: 5, cursor: 30}) ||
		j.covers(checkpoint{journal: 5, cursor: 29}) ||
		j.covers(checkpoint{journal: 4, cursor: 35}) ||
		j.covers(checkpoint{journal: 5, cursor: 81}) {
		t.Fatal("incorrect checkpoint validation")
	}
	b := make([]byte, 8+64)
	binary.LittleEndian.PutUint64(b, 80)
	binary.LittleEndian.PutUint32(b[8:], 64)
	binary.LittleEndian.PutUint16(b[12:], 2)
	binary.LittleEndian.PutUint64(b[24:], 67)
	binary.LittleEndian.PutUint32(b[48:], journalReasons)
	next, parents, err := journalParents(b)
	if next != 80 || len(parents) != 1 || err != nil {
		t.Fatalf("next=%d parents=%v err=%v", next, parents, err)
	}
	if _, ok := parents[67]; !ok {
		t.Fatal("missed parent ID")
	}
	if _, _, err := journalParents(b[:len(b)-1]); err == nil {
		t.Fatal("accepted a truncated journal record")
	}
}

func TestUSNReplayOnNTFS(t *testing.T) {
	root := indexRoot{Path: t.TempDir()}
	volume := volumeFor(root.Path)
	j, info, err := openJournal(volume)
	if err != nil {
		t.Skipf("USN unavailable for this token and volume: %v", err)
	}
	defer j.close()
	db := testStore(t, filepath.Join(t.TempDir(), "needle.db"))
	defer db.close()
	idx := diskIndex{db: db, cancel: neverCancel}
	cp := checkpoint{volume.id, info.id, info.next}
	if err := idx.rebuild(root, cp); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root.Path, "USNDocument.txt")
	putTestFile(t, file)
	info, err = j.info()
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.replay(root, j, info, cp); err != nil {
		t.Fatal(err)
	}
	requireSearch(t, db, "document", file)
}

func BenchmarkSQLiteLookup250k(b *testing.B) {
	db, err := openSQLite(filepath.Join(b.TempDir(), "needle.db"), true)
	if err != nil {
		b.Fatal(err)
	}
	defer db.close()
	if err := initializeStore(db); err != nil {
		b.Fatal(err)
	}
	err = db.transaction(func() error {
		if err := saveCheckpoint(db, indexRoot{Path: `C:\`}, checkpoint{}); err != nil {
			return err
		}
		for i := 0; i < 250000; i++ {
			name := fmt.Sprintf("file-%06d.txt", i)
			if err := db.rows(putNode, nil, `C:\`, `C:\Sample\`+name, `C:\Sample`, "file", name, int64(0)); err != nil {
				return err
			}
		}
		return db.rows(putNode, nil, `C:\`, `C:\Sample\Needle.exe`, `C:\Sample`, "app", "needle.exe", int64(0))
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rows, err := searchStore(db, "needle", 8, neverCancel)
		if err != nil || len(rows) != 1 {
			b.Fatal(rows, err)
		}
	}
}
