package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func neverCancel() bool { return false }
func TestCalculator(t *testing.T) {
	for s, w := range map[string]string{"125 * 48": "6000", "2+3*4": "14", "(2+3)*4": "20", "-2^2": "-4", "2^3^2": "512", "2^-2": "0.25", "1,5 + 2,5": "4", "-0+0": "0"} {
		if g, ok := calculate(s); !ok || g != w {
			t.Errorf("%q => %q %v; want %q", s, g, ok, w)
		}
	}
	for _, s := range []string{"123", "1/0", "1+", "2**3", "calc.exe", "2;dir", "(", "3 4", "2^99999"} {
		if _, ok := calculate(s); ok {
			t.Errorf("accepted %q", s)
		}
	}
}
func TestIndex(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "files")
	os.MkdirAll(filepath.Join(root, "Projects"), 0755)
	for _, p := range []string{"Dockerfile", "Docker Desktop.exe", "docker-compose.yml", "Отчёт.docx", "Steam.exe"} {
		if e := os.WriteFile(filepath.Join(root, "Projects", p), []byte(""), 0644); e != nil {
			t.Fatal(e)
		}
	}
	idx := filepath.Join(dir, "idx")
	f, e := os.Create(idx)
	if e != nil {
		t.Fatal(e)
	}
	stats, e := writeIndex(f, []indexRoot{{root, false}}, func(string, os.DirEntry) bool { return false }, neverCancel, nil)
	f.Close()
	if e != nil || stats.Count != 6 {
		t.Fatalf("%+v %v", stats, e)
	}
	got, e := makeResults([]string{idx}, "docker", neverCancel)
	if e != nil || len(got) != 4 || got[0].Name != "Docker Desktop.exe" {
		t.Fatalf("%+v %v", got, e)
	}
	got, e = makeResults([]string{idx}, "ЫЕУФЬ", neverCancel)
	if e != nil || got[0].Name != "Steam.exe" {
		t.Fatalf("layout: %+v", got)
	}
	got, e = makeResults([]string{idx}, "отчёт", neverCancel)
	if e != nil || got[0].Name != "Отчёт.docx" {
		t.Fatalf("cyrillic: %+v", got)
	}
	got, _ = makeResults([]string{idx}, "Projects/Dockerfile", neverCancel)
	if got[0].Name != "Dockerfile" {
		t.Fatalf("path: %+v", got)
	}
	if _, e = searchIndexes([]string{idx}, "docker", 8, func() bool { return true }); e != errCanceled {
		t.Fatal("cancellation")
	}
}
func TestURLs(t *testing.T) {
	for _, s := range []string{"youtube.com", "https://example.com/a", "https://example.org:8080/a"} {
		if _, ok := browserURL(s); !ok {
			t.Errorf("rejected %s", s)
		}
	}
	for _, s := range []string{"docker-compose.yml", "report.pdf", "file:///c:/foo", "javascript:alert(1)", "https://foo@bar.com", "a b"} {
		if _, ok := browserURL(s); ok {
			t.Errorf("accepted %s", s)
		}
	}
}
func BenchmarkSearch250k(b *testing.B) {
	p := filepath.Join(b.TempDir(), "index")
	f, e := os.Create(p)
	if e != nil {
		b.Fatal(e)
	}
	fmt.Fprintln(f, indexVersion)
	var sb strings.Builder
	for i := 0; i < 250000; i++ {
		fmt.Fprintf(&sb, "file\tfile-%06d.txt\t/home/user/projects/file-%06d.txt\n", i, i)
	}
	sb.WriteString("app\tneedle.exe\t/home/user/Needle.exe\n")
	f.WriteString(sb.String())
	f.Close()
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r, e := searchIndexes([]string{p}, "needle", 8, neverCancel)
		if e != nil || len(r) != 1 {
			b.Fatal(r, e)
		}
	}
}
