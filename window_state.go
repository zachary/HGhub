package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type windowGeometry struct {
	Width     float64 `json:"width"`
	Height    float64 `json:"height"`
	Maximized bool    `json:"maximized"`
}

type windowStateStore struct {
	path string
	mu   sync.Mutex
	geom windowGeometry
}

func loadWindowState(dataDir string) (*windowStateStore, error) {
	store := &windowStateStore{
		path: filepath.Join(dataDir, "window.json"),
		geom: windowGeometry{Width: 1200, Height: 780},
	}
	// State is best effort: missing or corrupt files fall back to defaults.
	raw, err := os.ReadFile(store.path)
	if err != nil {
		return store, nil
	}
	var saved windowGeometry
	if err := json.Unmarshal(raw, &saved); err != nil {
		return store, nil
	}
	if saved.Width <= 0 || saved.Height <= 0 || saved.Width > 10000 || saved.Height > 10000 {
		return store, nil
	}
	store.geom = saved
	return store, nil
}

func (s *windowStateStore) initial() windowGeometry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.geom
}

func (s *windowStateStore) update(window *application.WebviewWindow) {
	if window == nil {
		return
	}
	if window.IsFullscreen() || window.IsMinimised() {
		return
	}
	width, height := window.Size()
	maximized := window.IsMaximised()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.geom.Maximized = maximized
	if !maximized && width > 0 && height > 0 {
		s.geom.Width = float64(width)
		s.geom.Height = float64(height)
	}
}

func (s *windowStateStore) save() {
	s.mu.Lock()
	geom := s.geom
	s.mu.Unlock()
	raw, err := json.Marshal(geom)
	if err != nil {
		return
	}
	temp := s.path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(temp, s.path)
}
