package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Комната без воркера: проверяем очередь и продолжение цикла без запуска браузера.
func proxyTestServer(t *testing.T) (*server, *Room) {
	room := &Room{ID: "test", queue: make(chan *Job, 10)}
	s := &server{
		rooms: map[string]*Room{room.ID: room}, jobs: map[string]*Job{},
		runsDir: t.TempDir(), dataDir: t.TempDir(),
		proxies: &proxyStore{list: []*Proxy{
			{ID: "a", Host: "first", Port: 8080, OK: true},
			{ID: "b", Host: "offline", Port: 8080},
			{ID: "c", Host: "last", Port: 8080, OK: true},
		}},
	}
	s.loadSettings(2)
	return s, room
}

func TestEachProxyLoop(t *testing.T) {
	s, room := proxyTestServer(t)
	s.proxies.list = append(s.proxies.list, &Proxy{ID: "d", Host: "other", Port: 8080, OK: true})
	req := httptest.NewRequest(http.MethodPost, "/api/runs", strings.NewReader(
		`{"url":"https://game.test","proxyId":"each","loop":true,"noAds":true,"locale":"auto"}`))
	w := httptest.NewRecorder()
	s.handleCreate(w, req)
	var result struct {
		Queued int `json:"queued"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Queued != 1 || len(room.queue) != 1 {
		t.Fatalf("ожидался один цикл: %d %s", w.Code, w.Body)
	}
	first := <-room.queue
	if first.LoopID == "" || len(first.ProxyQueue) != 2 {
		t.Fatalf("неверный первый круг: %+v", first)
	}
	first.Status, first.Started = statusRunning, &first.Created
	s.save(first)
	j := first
	last := ""
	for pass := range 3 {
		want := map[string]bool{"a": true, "c": true, "d": true}
		for i := range 3 {
			if !want[j.ProxyID] || j.ProxyID == last || j.LoopID != first.LoopID || j.Round != 3*pass+i+1 || j.Locale != "auto" {
				t.Fatalf("неверная ротация после %s: %+v", last, j)
			}
			delete(want, j.ProxyID)
			last = j.ProxyID
			j.Status = statusPassed
			if i == 1 {
				j.Status = statusFailed
			}
			j = s.nextRound(j)
		}
	}

	// На диске остался идущий первый круг. Продолжаем тот же перемешанный проход.
	s.jobs = map[string]*Job{}
	s.loadJobs()
	if len(room.queue) != 1 || (<-room.queue).ProxyID != first.ProxyQueue[0] {
		t.Fatal("после перезапуска ожидался следующий рабочий прокси")
	}
}

func TestProxyAvailabilityBetweenRounds(t *testing.T) {
	s, _ := proxyTestServer(t)
	j := &Job{Loop: true, Batch: true, ProxyID: "a"}
	next := s.nextRound(j)
	s.proxies.list[2].OK = false // сломался, пока прогон ждал в очереди
	if p, err := s.proxyForRun(next); err != nil || p.ID != "a" {
		t.Fatalf("нужен единственный оставшийся прокси, получено %v, %v", p, err)
	}
	s.proxies.list[0].OK = false
	if _, err := s.proxyForRun(next); err == nil {
		t.Fatal("без рабочих прокси нельзя запускать браузер напрямую")
	}
}

func TestEachProxyOnce(t *testing.T) {
	s, room := proxyTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/runs", strings.NewReader(
		`{"url":"https://game.test","proxyId":"each"}`))
	w := httptest.NewRecorder()
	s.handleCreate(w, req)
	if w.Code != http.StatusCreated || len(room.queue) != 2 {
		t.Fatalf("ожидалось два разовых прогона: %d %s", w.Code, w.Body)
	}
	want := map[string]bool{"a": true, "c": true}
	for range 2 {
		j := <-room.queue
		if j.Loop || !j.Batch || !want[j.ProxyID] {
			t.Fatalf("лишний прогон: %+v", j)
		}
		delete(want, j.ProxyID)
	}
}

func TestRestoreRooms(t *testing.T) {
	for _, mode := range []string{"button", "cold", "disabled", "disabled-button"} {
		t.Run(mode, func(t *testing.T) {
			s, room := proxyTestServer(t)
			other := &Room{ID: "other", queue: make(chan *Job, 10)}
			s.rooms[other.ID] = other
			s.settings.AutoRestart = !strings.HasPrefix(mode, "disabled")
			add := func(r *Room, j *Job) {
				t.Helper()
				if _, err := s.enqueue(r, j); err != nil {
					t.Fatal(err)
				}
			}
			run := &Job{URL: "https://a.test", TemplateID: "game", Program: "watcher", SessionMin: 2, SessionMax: 7,
				Keys: "X Y", Headless: true, Scenario: []Step{{Action: "wait", Ms: 55}}, Setup: []Step{{Action: "key", Key: "X"}}}
			add(room, run)
			run.Status, run.Started = statusRunning, &run.Created
			s.save(run)
			add(room, &Job{URL: "https://b.test", ProxyID: "a", Batch: true})
			add(room, &Job{URL: "https://c.test", Loop: true, Round: 1, Batch: true, NoAds: true, ProxyID: "c", ProxyQueue: []string{"a"}})
			paused := &Job{URL: "https://d.test", Loop: true, Round: 4, NoAds: true, Warp: true}
			add(other, paused)
			paused.Status, paused.Continuing, paused.Started = statusFailed, true, &paused.Created
			s.save(paused)
			stopped := &Job{URL: "https://e.test", Loop: true, Round: 3, NoAds: true}
			add(other, stopped)
			stopped.Status, stopped.Continuing = statusFailed, true
			stopped.stopLocked()
			s.save(stopped)

			if strings.HasSuffix(mode, "button") {
				if err := s.prepareRestart(); err != nil {
					t.Fatal(err)
				}
			}
			s.restarting = false
			s.jobs = map[string]*Job{}
			room.queue, other.queue = make(chan *Job, 10), make(chan *Job, 10)
			s.loadJobs()
			if !s.settings.AutoRestart {
				if len(room.queue)+len(other.queue) != 0 {
					t.Fatal("автовосстановление выключено")
				}
				s.settings.AutoRestart = true
				s.jobs = map[string]*Job{}
				s.loadJobs()
				if len(room.queue)+len(other.queue) != 0 {
					t.Fatal("прошлые прогоны не должны воскресать после включения галочки")
				}
				return
			}
			if len(room.queue) != 3 || len(other.queue) != 1 {
				t.Fatalf("восстановлено %d и %d прогонов", len(room.queue), len(other.queue))
			}
			a, b, c := <-room.queue, <-room.queue, <-room.queue
			if a.URL != run.URL || a.TemplateID != "game" || a.Program != "watcher" || !a.Headless || a.Keys != "X Y" ||
				a.SessionMin != 2 || a.SessionMax != 7 || a.Setup[0].Key != "X" || a.Scenario[0].Ms != 55 || b.ProxyID != "a" ||
				c.Round != 1 || c.ProxyID != "c" || c.ProxyQueue[0] != "a" {
				t.Fatal("изменились настройки или порядок очереди")
			}
			if d := <-other.queue; d.Round != 5 || !d.Warp || d.LoopID != paused.LoopID || d.StopRequested {
				t.Fatalf("неверное продолжение цикла: %+v", d)
			}
		})
	}
}

func TestAutoRestartSetting(t *testing.T) {
	s, _ := proxyTestServer(t)
	if err := os.WriteFile(filepath.Join(s.dataDir, "settings.json"), []byte(`{"maxParallel":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.loadSettings(2)
	if !s.settings.AutoRestart || s.settings.MaxParallel != 3 {
		t.Fatal("при обновлении приложения галочка должна быть включена")
	}
	for _, body := range []string{`{"autoRestart":false}`, `{"maxParallel":4}`} {
		w := httptest.NewRecorder()
		s.handleSettings(w, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatal(w.Body)
		}
	}
	s.loadSettings(2)
	if s.settings.AutoRestart || s.settings.MaxParallel != 4 {
		t.Fatalf("настройки после перезапуска: %+v", s.settings)
	}
}
