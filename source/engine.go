package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type result struct {
	Kind, Name, Path string
	Score            int
}

const maxLocal = 8
const indexVersion = "NEEDLE1"

type indexStats struct {
	Count, Skipped int
	Duration       time.Duration
}
type indexRoot struct {
	Path string
	Apps bool
}

func cleanName(kind, path string) string {
	name := filepath.Base(path)
	if kind == "app" && strings.EqualFold(filepath.Ext(name), ".lnk") {
		return strings.TrimSuffix(name, filepath.Ext(name))
	}
	return name
}

// A streaming index avoids retaining every file name and path in the heap.
func writeIndex(w io.Writer, roots []indexRoot, skip func(string, fs.DirEntry) bool, canceled func() bool, progress func(int)) (indexStats, error) {
	start := time.Now()
	b := bufio.NewWriterSize(w, 256*1024)
	if _, err := fmt.Fprintln(b, indexVersion); err != nil {
		return indexStats{}, err
	}
	var stats indexStats
	for _, root := range roots {
		err := filepath.WalkDir(root.Path, func(path string, d fs.DirEntry, err error) error {
			if canceled() {
				return errCanceled
			}
			if err != nil {
				stats.Skipped++
				return nil
			}
			if path == root.Path {
				return nil
			}
			if skip(path, d) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			kind := "file"
			switch {
			case d.IsDir():
				kind = "folder"
			case root.Apps && (strings.EqualFold(filepath.Ext(path), ".lnk") || strings.EqualFold(filepath.Ext(path), ".url")):
				kind = "app"
			case strings.EqualFold(filepath.Ext(path), ".exe"):
				kind = "app"
			}
			if root.Apps && kind != "app" {
				return nil
			}
			// Control characters aren't valid in Windows file names; avoid corrupt rows on other platforms.
			if strings.ContainsAny(path, "\r\n\t") {
				return nil
			}
			name := cleanName(kind, path)
			if _, err := fmt.Fprintf(b, "%s\t%s\t%s\n", kind, strings.ToLower(name), path); err != nil {
				return err
			}
			stats.Count++
			if stats.Count%2000 == 0 && progress != nil {
				progress(stats.Count)
			}
			return nil
		})
		if err != nil {
			return stats, err
		}
	}
	stats.Duration = time.Since(start)
	return stats, b.Flush()
}

var errCanceled = errors.New("canceled")

func foldLayout(s string) string {
	en := []rune("qwertyuiop[]asdfghjkl;'zxcvbnm,.")
	ru := []rune("йцукенгшщзхъфывапролджэячсмитьбю")
	hasRU := strings.ContainsAny(s, string(ru))
	return strings.Map(func(r rune) rune {
		if hasRU {
			for i, x := range ru {
				if r == x {
					return en[i]
				}
			}
		} else {
			for i, x := range en {
				if r == x {
					return ru[i]
				}
			}
		}
		return r
	}, s)
}

type searchPattern struct {
	Text  []byte
	Terms [][]byte
}

func pattern(s string) searchPattern {
	p := searchPattern{Text: []byte(s)}
	for _, t := range strings.Fields(s) {
		p.Terms = append(p.Terms, []byte(t))
	}
	return p
}
func nameScore(name []byte, p searchPattern) int {
	if len(p.Text) == 0 {
		return 0
	}
	if bytes.Equal(name, p.Text) {
		return 1100
	}
	if bytes.HasPrefix(name, p.Text) {
		return 900
	}
	if bytes.Contains(name, p.Text) {
		return 760
	}
	if len(p.Terms) > 1 {
		for _, t := range p.Terms {
			if !bytes.Contains(name, t) {
				return 0
			}
		}
		return 620
	}
	return 0
}
func insertResult(top []result, r result, limit int) []result {
	n := sort.Search(len(top), func(i int) bool {
		return top[i].Score < r.Score || (top[i].Score == r.Score && len(top[i].Path) > len(r.Path))
	})
	if n >= limit {
		return top
	}
	for _, old := range top {
		if strings.EqualFold(old.Path, r.Path) {
			return top
		}
	}
	if len(top) < limit {
		top = append(top, result{})
	}
	copy(top[n+1:], top[n:len(top)-1])
	top[n] = r
	return top
}

func searchIndexes(paths []string, q string, limit int, canceled func() bool) ([]result, error) {
	q = strings.TrimSpace(strings.ToLower(q))
	if q == "" || limit <= 0 {
		return nil, nil
	}
	primary, alternate := pattern(q), pattern(foldLayout(q))
	isPath := strings.ContainsAny(q, "/\\")
	top := make([]result, 0, limit)
	for _, idx := range paths {
		if canceled() {
			return nil, errCanceled
		}
		f, err := os.Open(idx)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return top, err
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 64*1024), 512*1024)
		if !s.Scan() || s.Text() != indexVersion {
			f.Close()
			continue
		}
		i := 0
		for s.Scan() {
			i++
			if i%256 == 0 && canceled() {
				f.Close()
				return nil, errCanceled
			}
			line := s.Bytes()
			a := bytes.IndexByte(line, '\t')
			if a < 0 {
				continue
			}
			b := bytes.IndexByte(line[a+1:], '\t')
			if b < 0 {
				continue
			}
			b += a + 1
			name, path := line[a+1:b], line[b+1:]
			score := nameScore(name, primary)
			if score == 0 && !bytes.Equal(primary.Text, alternate.Text) {
				score = nameScore(name, alternate)
				if score > 0 {
					score -= 150
				}
			}
			if score == 0 && isPath {
				normalized := strings.ReplaceAll(strings.ToLower(string(path)), "\\", "/")
				qs := strings.ReplaceAll(q, "\\", "/")
				if strings.Contains(normalized, qs) {
					score = 420
				}
			}
			if score == 0 {
				continue
			}
			kind := string(line[:a])
			if kind == "app" {
				score += 60
			} else if kind == "folder" {
				score += 5
			}
			if len(top) == limit && score < top[len(top)-1].Score {
				continue
			}
			p := string(path)
			top = insertResult(top, result{kind, cleanName(kind, p), p, score}, limit)
		}
		err = s.Err()
		f.Close()
		if err != nil {
			return top, err
		}
	}
	return top, nil
}

// Arithmetic parser: not a script evaluator. No commands or external calls.
type parser struct {
	s        string
	i, depth int
	err      bool
}

func (p *parser) ws() {
	for p.i < len(p.s) && p.s[p.i] == ' ' {
		p.i++
	}
}
func (p *parser) take(c byte) bool {
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}
func (p *parser) expression() float64 {
	v := p.term()
	for !p.err {
		if p.take('+') {
			v += p.term()
		} else if p.take('-') {
			v -= p.term()
		} else {
			break
		}
	}
	return v
}
func (p *parser) term() float64 {
	v := p.unary()
	for !p.err {
		if p.take('*') {
			v *= p.unary()
		} else if p.take('/') {
			den := p.unary()
			if den == 0 {
				p.err = true
				return 0
			}
			v /= den
		} else {
			break
		}
	}
	return v
}
func (p *parser) unary() float64 {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > 80 {
		p.err = true
		return 0
	}
	if p.take('+') {
		return p.unary()
	}
	if p.take('-') {
		return -p.unary()
	}
	return p.power()
}
func (p *parser) power() float64 {
	v := p.atom()
	if p.take('^') {
		v = math.Pow(v, p.unary())
	}
	return v
}
func (p *parser) atom() float64 {
	if p.take('(') {
		v := p.expression()
		if !p.take(')') {
			p.err = true
		}
		return v
	}
	p.ws()
	start := p.i
	for p.i < len(p.s) && ((p.s[p.i] >= '0' && p.s[p.i] <= '9') || p.s[p.i] == '.') {
		p.i++
	}
	if start == p.i {
		p.err = true
		return 0
	}
	v, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if err != nil {
		p.err = true
	}
	return v
}
func calculate(input string) (string, bool) {
	s := strings.TrimSpace(input)
	if len(s) > 256 || s == "" {
		return "", false
	}
	s = strings.NewReplacer("×", "*", "÷", "/", "−", "-", ",", ".").Replace(s)
	// Bare numbers are valid filenames, not an arithmetic expression.
	if !strings.ContainsAny(s, "+-*/^()") {
		return "", false
	}
	for _, c := range s {
		if !unicode.IsDigit(c) && !strings.ContainsRune(" .+-*/^()", c) {
			return "", false
		}
	}
	p := parser{s: s}
	v := p.expression()
	p.ws()
	if p.err || p.i != len(s) || math.IsNaN(v) || math.IsInf(v, 0) {
		return "", false
	}
	if v == 0 {
		v = 0
	}
	return strconv.FormatFloat(v, 'g', 14, 64), true
}
func browserURL(q string) (string, bool) {
	q = strings.TrimSpace(q)
	if q == "" || strings.ContainsAny(q, " \t\r\n") {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(q), "https://") || strings.HasPrefix(strings.ToLower(q), "http://") {
		u, e := url.Parse(q)
		if e == nil && u.Hostname() != "" && u.User == nil {
			return u.String(), true
		}
		return "", false
	}
	if !strings.Contains(q, ".") || strings.ContainsAny(q, "\\:@") {
		return "", false
	}
	u, e := url.Parse("https://" + q)
	if e != nil || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	labels := strings.Split(u.Hostname(), ".")
	if len(labels) < 2 {
		return "", false
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 {
		return "", false
	}
	for _, r := range tld {
		if !unicode.IsLetter(r) {
			return "", false
		}
	}
	// Do not mistake ordinary file names for websites.
	if strings.Contains("|txt|pdf|doc|docx|xls|xlsx|ppt|pptx|exe|dll|lnk|zip|rar|png|jpg|webp|md|json|yaml|yml|py|go|rs|cpp|html|log|ini|cfg|bat|cmd|ps1|toml|xml|csv|ts|js|css|tsx|jsx|", "|"+strings.ToLower(tld)+"|") {
		return "", false
	}
	return u.String(), true
}
func makeResults(paths []string, q string, canceled func() bool) ([]result, error) {
	return makeResultsWith(func(q string, limit int, canceled func() bool) ([]result, error) {
		return searchIndexes(paths, q, limit, canceled)
	}, q, canceled)
}

func makeResultsWith(search func(string, int, func() bool) ([]result, error), q string, canceled func() bool) ([]result, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if v, ok := calculate(q); ok {
		return []result{{"calc", v, "Enter — копировать результат", 2000}, {"web", q, "https://www.google.com/search?q=" + url.QueryEscape(q), 0}}, nil
	}
	if filepath.IsAbs(q) {
		if info, e := os.Stat(q); e == nil {
			kind := "file"
			if info.IsDir() {
				kind = "folder"
			} else if strings.EqualFold(filepath.Ext(q), ".exe") {
				kind = "app"
			}
			return []result{{kind, cleanName(kind, q), q, 1800}}, nil
		}
	}
	top, err := search(q, maxLocal, canceled)
	if err == errCanceled {
		return nil, err
	}
	if u, ok := browserURL(q); ok {
		top = append(top, result{"url", q, u, 0})
	} else {
		top = append(top, result{"web", q, "https://www.google.com/search?q=" + url.QueryEscape(q), 0})
	}
	return top, err
}
