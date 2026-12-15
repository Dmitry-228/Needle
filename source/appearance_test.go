package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppearancePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "appearance.json")
	if value, err := loadAppearance(path); err != nil || value != defaultAppearance() {
		t.Fatalf("missing settings: %+v, %v", value, err)
	}
	for _, theme := range themes {
		want := appearance{Theme: theme, Transparency: 41, Width: 790}
		if err := saveAppearance(path, want); err != nil {
			t.Fatal(err)
		}
		if got, err := loadAppearance(path); err != nil || got != want {
			t.Fatalf("round trip: got %+v, %v; want %+v", got, err, want)
		}
	}
}

func TestAppearanceRejectsInvalidSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "appearance.json")
	if err := os.WriteFile(path, []byte(`{"theme":"unknown","acrylicTransparency":100,"width":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	want := appearance{Theme: acrylic, Transparency: maxTransparency, Width: minWidth}
	if got, err := loadAppearance(path); err != nil || got != want {
		t.Fatalf("sanitized settings: got %+v, %v; want %+v", got, err, want)
	}
	if err := os.WriteFile(path, []byte(`{"theme"`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadAppearance(path); err == nil || got != defaultAppearance() {
		t.Fatalf("corrupt settings: got %+v, %v", got, err)
	}
}
