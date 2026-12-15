package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

type theme string

const (
	acrylic theme = "Acrylic"
	dark    theme = "Dark"
	oled    theme = "OLED"
	light   theme = "Light"

	minTransparency = 10
	maxTransparency = 55
	minWidth        = 480
	maxWidth        = 960
)

var themes = [...]theme{acrylic, dark, oled, light}

type appearance struct {
	Theme        theme `json:"theme"`
	Transparency int   `json:"acrylicTransparency"`
	Width        int32 `json:"width"`
}

func defaultAppearance() appearance {
	return appearance{Theme: acrylic, Transparency: 24, Width: 680}
}

func loadAppearance(path string) (appearance, error) {
	defaults := defaultAppearance()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaults, nil
	}
	if err != nil {
		return defaults, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return defaults, err
	}
	if len(data) > 4096 {
		return defaults, errors.New("appearance file is too large")
	}
	value := defaults
	if err := json.Unmarshal(data, &value); err != nil {
		return defaults, err
	}
	switch value.Theme {
	case acrylic, dark, oled, light:
	default:
		value.Theme = defaults.Theme
	}
	value.Transparency = min(maxTransparency, max(minTransparency, value.Transparency))
	value.Width = min(maxWidth, max(minWidth, value.Width))
	return value, nil
}

func saveAppearance(path string, value appearance) error {
	f, err := os.CreateTemp(filepath.Dir(path), "appearance-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
