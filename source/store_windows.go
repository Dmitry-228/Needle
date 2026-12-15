package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const schema = `
CREATE TABLE roots (
    scope TEXT PRIMARY KEY, volume TEXT NOT NULL, journal INTEGER NOT NULL, cursor INTEGER NOT NULL,
    apps INTEGER NOT NULL, online INTEGER NOT NULL DEFAULT 1
) WITHOUT ROWID;
CREATE TABLE entries (
    id INTEGER PRIMARY KEY,
    scope TEXT NOT NULL, path TEXT NOT NULL, parent TEXT NOT NULL,
    kind TEXT NOT NULL, name TEXT NOT NULL, seen INTEGER NOT NULL,
    written INTEGER NOT NULL DEFAULT 0, changed INTEGER NOT NULL DEFAULT 0,
    UNIQUE(scope,path)
);
CREATE INDEX children ON entries(scope,parent);
CREATE INDEX directories ON entries(scope,path) WHERE kind IN ('dir','folder');
`

const trigramSchema = `
CREATE VIRTUAL TABLE names USING fts5(name, content='entries', content_rowid='id', tokenize='trigram case_sensitive 1');
CREATE TRIGGER names_insert AFTER INSERT ON entries WHEN new.kind<>'dir' BEGIN
    INSERT INTO names(rowid,name) VALUES(new.id,new.name);
END;
CREATE TRIGGER names_delete AFTER DELETE ON entries WHEN old.kind<>'dir' BEGIN
    INSERT INTO names(names,rowid,name) VALUES('delete',old.id,old.name);
END;
CREATE TRIGGER names_update AFTER UPDATE OF name,kind ON entries
WHEN old.name<>new.name OR (old.kind='dir')<>(new.kind='dir') BEGIN
    INSERT INTO names(names,rowid,name) SELECT 'delete',old.id,old.name WHERE old.kind<>'dir';
    INSERT INTO names(rowid,name) SELECT new.id,new.name WHERE new.kind<>'dir';
END;
`

type checkpoint struct {
	volume          string
	journal, cursor int64
}

func initializeStore(db *sqliteDB) error {
	if err := db.exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;"); err != nil {
		return err
	}
	var version int64
	if err := db.rows("PRAGMA user_version", func(row sqliteRow) bool {
		version = row.integer(0)
		return false
	}); err != nil {
		return err
	}
	switch version {
	case 0:
		return db.transaction(func() error {
			if err := db.exec(schema); err != nil {
				return err
			}
			if err := db.exec(trigramSchema); err != nil {
				var sqlite sqliteError
				if !errors.As(err, &sqlite) || (!strings.Contains(sqlite.text, "no such module") &&
					!strings.Contains(sqlite.text, "no such tokenizer")) {
					return err
				}
				return db.exec("PRAGMA user_version=1")
			}
			return db.exec("PRAGMA user_version=2")
		})
	case 1, 2:
		return db.rows("SELECT scope FROM roots LIMIT 1", nil)
	default:
		return fmt.Errorf("неподдерживаемая версия индекса: %d", version)
	}
}

func readCheckpoint(db *sqliteDB, scope string) (cp checkpoint, found bool, err error) {
	err = db.rows("SELECT volume,journal,cursor FROM roots WHERE scope=?", func(row sqliteRow) bool {
		cp = checkpoint{row.text(0), row.integer(1), row.integer(2)}
		found = true
		return false
	}, scope)
	return
}

func saveCheckpoint(db *sqliteDB, root indexRoot, cp checkpoint) error {
	apps := int64(0)
	if root.Apps {
		apps = 1
	}
	return db.rows(`INSERT OR REPLACE INTO roots(scope,volume,journal,cursor,apps) VALUES(?,?,?,?,?)`,
		nil, root.Path, cp.volume, cp.journal, cp.cursor, apps)
}

func kindOf(path string, directory, apps bool) string {
	if directory {
		if apps {
			return "dir"
		}
		return "folder"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".exe":
		return "app"
	case ".lnk", ".url":
		if apps {
			return "app"
		}
	}
	if apps {
		return ""
	}
	return "file"
}

// Use a binary range over the absolute path so that removing a directory never
// removes another directory with the same leading characters.
func descendants(path string) (string, string) {
	prefix := strings.TrimRight(path, `\`) + `\`
	return prefix, prefix[:len(prefix)-1] + "]"
}

func removeDescendants(db *sqliteDB, scope, path string) error {
	lower, upper := descendants(path)
	return db.rows("DELETE FROM entries WHERE scope=? AND path>=? AND path<?", nil, scope, lower, upper)
}

func removeTree(db *sqliteDB, scope, path string) error {
	if err := removeDescendants(db, scope, path); err != nil {
		return err
	}
	return db.rows("DELETE FROM entries WHERE scope=? AND path=?", nil, scope, path)
}

func matchingTerm(q string) string {
	longest := ""
	for _, term := range strings.Fields(q) {
		if len([]rune(term)) > len([]rune(longest)) {
			longest = term
		}
	}
	return longest
}

func ftsQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func rankName(name []byte, primary, alternate searchPattern) int {
	score := nameScore(name, primary)
	if score == 0 && string(primary.Text) != string(alternate.Text) {
		if score = nameScore(name, alternate); score > 0 {
			score -= 150
		}
	}
	return score
}

func searchStore(db *sqliteDB, q string, limit int, canceled func() bool) ([]result, error) {
	q = strings.TrimSpace(strings.ToLower(q))
	if q == "" || limit <= 0 {
		return nil, nil
	}
	if canceled() {
		return nil, errCanceled
	}
	stop := db.interruptible(canceled)
	defer stop()
	alternative := foldLayout(q)
	primary, alternate := pattern(q), pattern(alternative)
	term, other := matchingTerm(q), matchingTerm(alternative)
	isPath := strings.ContainsAny(q, `/\`)
	normalized := strings.ReplaceAll(q, `\`, "/")
	if !isPath && term == q && utf8.RuneCountInString(q) < 3 {
		return shortLookup(db, q, alternative, limit, canceled)
	}
	var version int64
	if err := db.rows("PRAGMA user_version", func(row sqliteRow) bool {
		version = row.integer(0)
		return false
	}); err != nil {
		return nil, err
	}

	const activeScopes = "scope IN (SELECT scope FROM roots WHERE online=1)"
	sql := "SELECT kind,name,path FROM entries WHERE kind<>'dir' AND " + activeScopes
	var args []any
	switch {
	case isPath:
		// Path queries retain Unicode folding. Most queries use the name index.
		if len(normalized) == utf8.RuneCountInString(normalized) {
			sql += " AND instr(lower(replace(path,char(92),'/')),?)>0"
			args = []any{normalized}
		}
	case version == 2 && len([]rune(term)) >= 3 && len([]rune(other)) >= 3:
		sql = "SELECT e.kind,e.name,e.path FROM names JOIN entries e ON e.id=names.rowid WHERE names MATCH ? AND e." + activeScopes
		expression := ftsQuote(term)
		if other != term {
			expression += " OR " + ftsQuote(other)
		}
		args = []any{expression}
	default:
		sql += " AND (instr(name,?)>0 OR instr(name,?)>0)"
		args = []any{term, other}
	}
	top := make([]result, 0, limit)
	err := db.rows(sql, func(row sqliteRow) bool {
		if canceled() {
			return false
		}
		score := rankName([]byte(row.text(1)), primary, alternate)
		var path string
		if score == 0 && isPath {
			path = row.text(2)
			if strings.Contains(strings.ReplaceAll(strings.ToLower(path), `\`, "/"), normalized) {
				score = 420
			}
		}
		if score == 0 {
			return true
		}
		kind := row.text(0)
		switch kind {
		case "app":
			score += 60
		case "folder":
			score += 5
		}
		if len(top) == limit && score < top[len(top)-1].Score {
			return true
		}
		if path == "" {
			path = row.text(2)
		}
		top = insertResult(top, result{kind, cleanName(kind, path), path, score}, limit)
		return true
	}, args...)
	if canceled() {
		return nil, errCanceled
	}
	return top, err
}

const shortLookupSQL = `WITH matches AS (
    SELECT kind,path,CASE
        WHEN name=?1 THEN 1100 WHEN instr(name,?1)=1 THEN 900 WHEN instr(name,?1)>0 THEN 760
        WHEN name=?2 THEN 950 WHEN instr(name,?2)=1 THEN 750 WHEN instr(name,?2)>0 THEN 610
        ELSE 0 END AS score
    FROM entries WHERE kind<>'dir' AND scope IN (SELECT scope FROM roots WHERE online=1)
)
SELECT kind,path,score+CASE kind WHEN 'app' THEN 60 WHEN 'folder' THEN 5 ELSE 0 END AS rank
FROM matches WHERE score>0 ORDER BY rank DESC,length(CAST(path AS BLOB)) LIMIT ?3`

func shortLookup(db *sqliteDB, query, alternative string, limit int, canceled func() bool) ([]result, error) {
	top := make([]result, 0, limit)
	err := db.rows(shortLookupSQL, func(row sqliteRow) bool {
		if canceled() {
			return false
		}
		kind, path, score := row.text(0), row.text(1), int(row.integer(2))
		top = insertResult(top, result{kind, cleanName(kind, path), path, score}, limit)
		return len(top) < limit
	}, query, alternative, int64(limit*3))
	if canceled() {
		return nil, errCanceled
	}
	return top, err
}
