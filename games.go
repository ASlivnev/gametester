package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// GameTemplate — шаблон игры: ссылка, настройки запуска и своё обучение бота.
// Обучение привязано к шаблону, а не к ссылке: одну игру на разных площадках (разные URL)
// можно вести одним шаблоном с общим опытом.
type GameTemplate struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	URL        string    `json:"url"`
	Program    string    `json:"program"`
	SessionMin int       `json:"sessionMinutes"`
	SessionMax int       `json:"sessionMaxMinutes,omitempty"` // >sessionMinutes — длительность случайная в диапазоне
	NoAds      bool      `json:"noAds"`
	Warp       bool      `json:"warp"`
	ProxyID    string    `json:"proxyId,omitempty"` // id прокси, «random» или «each»
	Locale     string    `json:"locale,omitempty"`  // язык браузера или «auto»
	Loop       bool      `json:"loop"`
	Headless   bool      `json:"headless"`
	Repeat     bool      `json:"repeat"`
	Scenario   []Step    `json:"scenario,omitempty"`
	Setup      []Step    `json:"setup,omitempty"` // подготовка до ожидания игры (меню, выбор управления)
	Keys       string    `json:"keys,omitempty"`  // клавиши игры: «W A S D U I O J K L Space»
	Note       string    `json:"note,omitempty"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
}

// Learning — чему бот научился в этой игре по одной программе.
type Learning struct {
	Program   string `json:"program"`
	Sessions  int    `json:"sessions"`
	Actions   int    `json:"actions"`   // опробованных действий
	AdButtons int    `json:"adButtons"` // запомненных кнопок rewarded-рекламы
	Screens   int    `json:"screens"`   // знакомых экранов
}

type gameStore struct {
	mu       sync.Mutex
	path     string
	brainDir string
	list     []*GameTemplate
}

func newGameStore(path, brainDir string) *gameStore {
	g := &gameStore{path: path, brainDir: brainDir}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &g.list)
	}
	return g
}

func (g *gameStore) saveLocked() error {
	data, err := json.MarshalIndent(g.list, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(g.path, data)
}

func (g *gameStore) all() []GameTemplate {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]GameTemplate, 0, len(g.list))
	for _, t := range g.list {
		out = append(out, *t)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

func (g *gameStore) get(id string) (GameTemplate, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, t := range g.list {
		if t.ID == id {
			return *t, true
		}
	}
	return GameTemplate{}, false
}

// create сохраняет новый шаблон. Если бот уже учился на этой ссылке без шаблона — опыт переносится.
func (g *gameStore) create(t GameTemplate) (GameTemplate, error) {
	t.ID = newID()
	t.Created, t.Updated = time.Now(), time.Now()
	g.mu.Lock()
	g.list = append(g.list, &t)
	err := g.saveLocked()
	g.mu.Unlock()
	if err != nil {
		return t, err
	}
	for _, p := range programs {
		src, dst := brainPath(g.brainDir, t.URL, p.ID), templateBrainPath(g.brainDir, t.ID, p.ID)
		if data, err := os.ReadFile(src); err == nil {
			if _, err := os.Stat(dst); os.IsNotExist(err) {
				writeFileAtomic(dst, data)
			}
		}
	}
	return t, nil
}

func (g *gameStore) update(t GameTemplate) (GameTemplate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, old := range g.list {
		if old.ID == t.ID {
			t.Created, t.Updated = old.Created, time.Now()
			g.list[i] = &t
			return t, g.saveLocked()
		}
	}
	return t, fmt.Errorf("шаблон не найден")
}

func (g *gameStore) remove(id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, t := range g.list {
		if t.ID == id {
			g.list = append(g.list[:i], g.list[i+1:]...)
			g.resetLearning(id)
			return g.saveLocked()
		}
	}
	return fmt.Errorf("шаблон не найден")
}

func (g *gameStore) resetLearning(id string) {
	for _, p := range programs {
		os.Remove(templateBrainPath(g.brainDir, id, p.ID))
	}
}

// learning читает файлы опыта шаблона по всем программам.
func (g *gameStore) learning(id string) []Learning {
	var out []Learning
	for _, p := range programs {
		data, err := os.ReadFile(templateBrainPath(g.brainDir, id, p.ID))
		if err != nil {
			continue
		}
		var b brain
		if json.Unmarshal(data, &b) != nil {
			continue
		}
		l := Learning{Program: p.ID, Sessions: b.Sessions, AdButtons: len(b.AdButtons), Screens: len(b.Seen)}
		for _, s := range b.Actions {
			if s.Tries > 0 {
				l.Actions++
			}
		}
		out = append(out, l)
	}
	return out
}

func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// writeFileAtomic пишет через временный файл и rename: файл никогда не бывает наполовину записан,
// даже если две комнаты одновременно сохраняют опыт одной игры.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	tmp.Close()
	os.Chmod(tmp.Name(), 0o644)
	return os.Rename(tmp.Name(), path)
}
