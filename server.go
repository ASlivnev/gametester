package main

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

const (
	statusQueued  = "queued"
	statusRunning = "running"
	statusPassed  = "passed"  // без ошибок
	statusErrors  = "errors"  // прошёл, но в консоли были ошибки
	statusFailed  = "failed"  // шаг или загрузка не прошли
	statusStopped = "stopped" // остановлен вручную или по таймауту
)

type Job struct {
	ID            string     `json:"id"`
	RoomID        string     `json:"roomId"`
	TemplateID    string     `json:"templateId,omitempty"`
	TemplateName  string     `json:"templateName,omitempty"`
	URL           string     `json:"url"`
	Scenario      []Step     `json:"scenario,omitempty"` // пусто — работает программа
	Setup         []Step     `json:"setup,omitempty"`    // подготовка до ожидания игры
	Keys          string     `json:"keys,omitempty"`     // клавиши игры, «W A S D Space»
	Headless      bool       `json:"headless"`
	Program       string     `json:"program"`
	SessionMin    int        `json:"sessionMinutes"`                  // длительность сессии, мин (или нижняя граница)
	SessionMax    int        `json:"sessionMaxMinutes,omitempty"`     // верхняя граница: длительность случайная в [min, max]
	SessionPlan   int        `json:"sessionPlannedMinutes,omitempty"` // выбранная для этого прогона длительность
	Repeat        bool       `json:"repeat"`
	NoAds         bool       `json:"noAds"`
	Warp          bool       `json:"warp"`
	ProxyID       string     `json:"proxyId,omitempty"`    // прокси из списка (фиксирован на весь цикл)
	ProxyLabel    string     `json:"proxyLabel,omitempty"` // «ip:port (RU, Moscow)» — для панели
	ProxyTry      int        `json:"proxyTry,omitempty"`   // разовый прогон: сколько раз уже сменили прокси после незагрузки
	Batch         bool       `json:"batch,omitempty"`      // из «по разу через каждый прокси»
	Locale        string     `json:"locale,omitempty"`     // язык браузера: ru-RU, en-US…; «auto» — по стране прокси
	GameLang      string     `json:"gameLang,omitempty"`   // язык, который увидела игра (Yandex SDK / lang страницы)
	Loop          bool       `json:"loop"`                 // после окончания сразу запустить следующий круг
	Round         int        `json:"round"`                // номер круга
	LoopID        string     `json:"loopId,omitempty"`     // id первого круга — общий для всего цикла
	Status        string     `json:"status"`
	Waiting       bool       `json:"waiting,omitempty"` // в очереди, ждёт свободного места (лимит одновременных комнат)
	Error         string     `json:"error,omitempty"`
	ConsoleErrors int        `json:"consoleErrors"`
	LoadMs        int64      `json:"loadMs,omitempty"`
	AdsShown      int        `json:"adsShown"`
	AdsClosed     int        `json:"adsClosed"`
	AdsStuck      int        `json:"adsStuck"`
	BotActions    int        `json:"botActions"`
	Created       time.Time  `json:"created"`
	Started       *time.Time `json:"started,omitempty"`
	Finished      *time.Time `json:"finished,omitempty"`

	stop          chan struct{}
	stopRequested bool
}

func (j *Job) active() bool { return j.Status == statusQueued || j.Status == statusRunning }

// Room — комната: своя очередь прогонов, свой виртуальный экран, своя история.
type Room struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Display int       `json:"display"`
	Created time.Time `json:"created"`

	queue chan *Job
	done  chan struct{}
	disp  *display
	live  *liveFrame
}

type settings struct {
	MaxParallel int `json:"maxParallel"` // сколько комнат могут играть одновременно
}

type server struct {
	mu       sync.Mutex
	jobs     map[string]*Job
	rooms    map[string]*Room
	settings settings

	slots     *slots
	paused    map[string]string // id цикла → комната: цикл в паузе между кругами (после незагрузившейся игры)
	pauseStop map[string]bool   // id цикла → «Стоп» нажат во время паузы
	games     *gameStore
	proxies   *proxyStore
	runsDir   string
	dataDir   string
	warpProxy string
	base      Config

	warpMu    sync.Mutex
	warpOK    bool
	warpCheck time.Time

	listenAddr string       // адрес панели (-serve)
	creds      *authCreds   // логин и пароль панели, если она видна в сети (nil — вход не нужен)
	srv        *http.Server // для перезапуска приложения
}

// warpUp — запущен ли WARP-прокси (слушает ли его порт). Проверка — подключением, ответ кешируется на 15 с;
// fresh — проверить заново (перед запуском прогона). Без адреса (-warp-proxy "") WARP выключен совсем.
func (s *server) warpUp(fresh bool) bool {
	if s.warpProxy == "" {
		return false
	}
	s.warpMu.Lock()
	defer s.warpMu.Unlock()
	if !fresh && time.Since(s.warpCheck) < 15*time.Second {
		return s.warpOK
	}
	host := s.warpProxy
	if u, err := url.Parse(s.warpProxy); err == nil && u.Host != "" {
		host = u.Host
	}
	c, err := net.DialTimeout("tcp", host, 500*time.Millisecond)
	if err == nil {
		c.Close()
	}
	s.warpOK, s.warpCheck = err == nil, time.Now()
	return s.warpOK
}

func serve(addr, runsDir, dataDir, warpProxy, authSpec string, maxParallel int, base Config) error {
	for _, d := range []string{runsDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	s := &server{
		jobs: map[string]*Job{}, rooms: map[string]*Room{}, paused: map[string]string{}, pauseStop: map[string]bool{},
		runsDir: runsDir, dataDir: dataDir, warpProxy: warpProxy, base: base,
		games:   newGameStore(filepath.Join(dataDir, "games.json"), base.BrainDir),
		proxies: newProxyStore(filepath.Join(dataDir, "proxies.json")),
	}
	s.settings.MaxParallel = maxParallel
	if data, err := os.ReadFile(filepath.Join(dataDir, "settings.json")); err == nil {
		json.Unmarshal(data, &s.settings)
	}
	s.slots = &slots{max: s.settings.MaxParallel}
	s.loadRooms()
	s.loadJobs()
	go s.reaper()
	sys := newSysMonitor(func() map[int]string {
		s.mu.Lock()
		defer s.mu.Unlock()
		m := map[int]string{}
		for _, r := range s.rooms {
			m[r.Display] = r.ID
		}
		return m
	}, func(id string) string {
		if r := s.room(id); r != nil {
			return r.Name
		}
		return id
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/programs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, programs)
	})
	mux.HandleFunc("GET /api/system", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, sys.get())
	})
	mux.HandleFunc("POST /api/system/reboot", s.handleReboot)
	mux.HandleFunc("POST /api/app/restart", s.handleRestart)
	mux.HandleFunc("GET /api/network", s.handleNetwork)
	mux.HandleFunc("GET /api/proxies", s.handleProxies)
	mux.HandleFunc("POST /api/proxies", s.handleProxyAdd)
	mux.HandleFunc("POST /api/proxies/check", s.handleProxyCheck)
	mux.HandleFunc("DELETE /api/proxies/{id}", s.handleProxyDelete)
	mux.HandleFunc("GET /api/settings", s.handleSettings)
	mux.HandleFunc("PUT /api/settings", s.handleSettings)

	mux.HandleFunc("GET /api/rooms", s.handleRooms)
	mux.HandleFunc("POST /api/rooms", s.handleRoomCreate)
	mux.HandleFunc("PATCH /api/rooms/{id}", s.handleRoomRename)
	mux.HandleFunc("DELETE /api/rooms/{id}", s.handleRoomDelete)
	mux.HandleFunc("POST /api/rooms/{id}/runs", s.handleCreate)
	mux.HandleFunc("POST /api/rooms/{id}/stop", s.handleRoomStop)
	mux.HandleFunc("GET /api/rooms/{id}/frame", s.handleRoomFrame)
	mux.HandleFunc("/vnc/{id}/{path...}", s.handleVNC)

	mux.HandleFunc("GET /api/templates", s.handleTemplates)
	mux.HandleFunc("POST /api/templates", s.handleTemplateSave)
	mux.HandleFunc("PUT /api/templates/{id}", s.handleTemplateSave)
	mux.HandleFunc("DELETE /api/templates/{id}", s.handleTemplateDelete)
	mux.HandleFunc("POST /api/templates/{id}/reset", s.handleTemplateReset)

	mux.HandleFunc("GET /api/runs", s.handleList)
	mux.HandleFunc("POST /api/runs", s.handleCreate) // без комнаты — в первую
	mux.HandleFunc("GET /api/runs/{id}", s.handleGet)
	mux.HandleFunc("POST /api/runs/{id}/stop", s.handleStop)
	mux.Handle("GET /files/", http.StripPrefix("/files/", http.FileServer(http.Dir(runsDir))))

	handler, creds, err := withAuth(addr, dataDir, authSpec, mux)
	if err != nil {
		return err
	}
	s.listenAddr, s.creds = addr, creds
	ln, err := net.Listen("tcp", addr)
	for i := 0; err != nil && os.Getenv("GT_RESTARTED") != "" && i < 20; i++ {
		time.Sleep(500 * time.Millisecond) // после перезапуска кнопкой старый процесс может ещё держать порт
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler}
	s.srv = srv
	// 0.0.0.0 — это только IPv4, а «localhost» в браузере на Windows часто сначала идёт на IPv6 (::1).
	// Дополнительно слушаем [::1] — тоже только этот компьютер, в сеть ничего лишнего не открывается.
	if host, port, _ := net.SplitHostPort(addr); host == "0.0.0.0" {
		if ln6, err := net.Listen("tcp6", net.JoinHostPort("::1", port)); err == nil {
			go srv.Serve(ln6)
		}
	}
	log.Printf("веб-интерфейс на http://%s, одновременно играют до %d комнат", addr, s.settings.MaxParallel)
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	select {} // сервер закрыт перезапуском кнопкой — процесс завершит restart()
}

// ---------- комнаты ----------

func (s *server) loadRooms() {
	var list []*Room
	if data, err := os.ReadFile(filepath.Join(s.dataDir, "rooms.json")); err == nil {
		json.Unmarshal(data, &list)
	}
	for _, r := range list {
		s.startRoom(r)
	}
	if len(list) == 0 {
		s.addRoom("Комната 1")
	}
}

// saveRoomsLocked — под s.mu.
func (s *server) saveRoomsLocked() {
	list := s.roomListLocked()
	data, _ := json.MarshalIndent(list, "", "  ")
	writeFileAtomic(filepath.Join(s.dataDir, "rooms.json"), data)
}

func (s *server) roomListLocked() []*Room {
	list := make([]*Room, 0, len(s.rooms))
	for _, r := range s.rooms {
		list = append(list, r)
	}
	sort.Slice(list, func(a, b int) bool { return list[a].Created.Before(list[b].Created) })
	return list
}

func (s *server) startRoom(r *Room) {
	r.queue = make(chan *Job, 100)
	r.done = make(chan struct{})
	r.disp = &display{num: r.Display}
	r.live = &liveFrame{}
	s.mu.Lock()
	s.rooms[r.ID] = r
	s.mu.Unlock()
	go s.roomWorker(r)
}

func (s *server) addRoom(name string) *Room {
	s.mu.Lock()
	num := 100
	for _, r := range s.rooms {
		num = max(num, r.Display)
	}
	s.mu.Unlock()
	r := &Room{ID: newID(), Name: name, Display: num + 1, Created: time.Now()}
	s.startRoom(r)
	s.mu.Lock()
	s.saveRoomsLocked()
	s.mu.Unlock()
	return r
}

func (s *server) room(id string) *Room {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rooms[id]
}

func (s *server) firstRoom() *Room {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.roomListLocked(); len(l) > 0 {
		return l[0]
	}
	return nil
}

// roomWorker — прогоны комнаты по очереди, по одному.
func (s *server) roomWorker(r *Room) {
	for {
		select {
		case <-r.done:
			return
		case j := <-r.queue:
			s.runJob(r, j)
		}
	}
}

// reaper гасит экраны комнат, где давно ничего не идёт и никто не смотрит.
func (s *server) reaper() {
	for range time.Tick(30 * time.Second) {
		s.mu.Lock()
		var idle []*display
		for _, r := range s.rooms {
			if s.roomBusyLocked(r.ID) {
				r.disp.touch()
				continue
			}
			if r.disp.idle(10 * time.Minute) {
				idle = append(idle, r.disp)
			}
		}
		s.mu.Unlock()
		for _, d := range idle {
			d.stop()
		}
	}
}

func (s *server) roomBusyLocked(roomID string) bool {
	for _, j := range s.jobs {
		if j.RoomID == roomID && j.Status == statusRunning {
			return true
		}
	}
	return false
}

type roomView struct {
	*Room
	Status    string     `json:"status"` // idle, running, waiting, queued
	Current   *Job       `json:"current,omitempty"`
	Queued    int        `json:"queued"`
	Last      *Job       `json:"last,omitempty"`
	FrameAt   *time.Time `json:"frameAt,omitempty"`
	DisplayUp bool       `json:"displayUp"`
}

func (s *server) handleRooms(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var out []roomView
	for _, room := range s.roomListLocked() {
		v := roomView{Room: room, Status: "idle", DisplayUp: room.disp.running()}
		for _, j := range s.jobs {
			if j.RoomID != room.ID {
				continue
			}
			c := *j
			c.Scenario = nil
			switch {
			case j.Status == statusRunning:
				v.Current, v.Status = &c, "running"
			case j.Status == statusQueued:
				v.Queued++
				if v.Current == nil && j.Waiting {
					v.Current, v.Status = &c, "waiting"
				}
			case j.Finished != nil && (v.Last == nil || j.Finished.After(*v.Last.Finished)):
				v.Last = &c
			}
		}
		if v.Status == "idle" && v.Queued > 0 {
			v.Status = "queued"
		}
		if _, at := room.live.get(); !at.IsZero() {
			v.FrameAt = &at
		}
		out = append(out, v)
	}
	used, maxP := s.slots.state()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"rooms": out, "slotsUsed": used, "slotsMax": maxP, "warp": s.warpUp(false), "vnc": virtualDisplay})
}

func (s *server) handleRoomCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	name := strings.TrimSpace(req.Name)
	if name == "" {
		s.mu.Lock()
		name = fmt.Sprintf("Комната %d", len(s.rooms)+1)
		s.mu.Unlock()
	}
	writeJSON(w, http.StatusCreated, s.addRoom(name))
}

func (s *server) handleRoomRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[r.PathValue("id")]
	if room == nil {
		httpError(w, http.StatusNotFound, "комната не найдена")
		return
	}
	if n := strings.TrimSpace(req.Name); n != "" {
		room.Name = n
		s.saveRoomsLocked()
	}
	writeJSON(w, http.StatusOK, room)
}

// stopRoomJobsLocked останавливает идущий прогон комнаты и очищает её очередь (циклы тоже).
func (s *server) stopRoomJobsLocked(roomID string) []*Job {
	for id, rid := range s.paused { // циклы в паузе между кругами
		if rid == roomID {
			s.pauseStop[id] = true
		}
	}
	var changed []*Job
	for _, j := range s.jobs {
		if j.RoomID == roomID && j.active() && j.stop != nil && !j.stopRequested {
			j.stopRequested = true
			close(j.stop)
			if j.Status == statusQueued {
				j.Status = statusStopped
			}
			changed = append(changed, j)
		}
	}
	return changed
}

func (s *server) handleRoomStop(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.rooms[r.PathValue("id")] == nil {
		s.mu.Unlock()
		httpError(w, http.StatusNotFound, "комната не найдена")
		return
	}
	changed := s.stopRoomJobsLocked(r.PathValue("id"))
	s.mu.Unlock()
	for _, j := range changed {
		s.save(j)
	}
	writeJSON(w, http.StatusOK, map[string]int{"stopped": len(changed)})
}

func (s *server) handleRoomDelete(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	room := s.rooms[r.PathValue("id")]
	if room == nil {
		s.mu.Unlock()
		httpError(w, http.StatusNotFound, "комната не найдена")
		return
	}
	if len(s.rooms) == 1 {
		s.mu.Unlock()
		httpError(w, http.StatusBadRequest, "последнюю комнату удалить нельзя")
		return
	}
	changed := s.stopRoomJobsLocked(room.ID)
	delete(s.rooms, room.ID)
	close(room.done)
	s.saveRoomsLocked()
	s.mu.Unlock()
	for _, j := range changed {
		s.save(j)
	}
	go func() { // даём браузеру закрыться, потом гасим экран
		time.Sleep(5 * time.Second)
		room.disp.stop()
	}()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) handleRoomFrame(w http.ResponseWriter, r *http.Request) {
	room := s.room(r.PathValue("id"))
	if room == nil {
		http.NotFound(w, r)
		return
	}
	img, _ := room.live.get()
	if img == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(img)
}

// handleVNC — живой экран комнаты: noVNC и websocket к её x11vnc. Экран поднимается по требованию.
func (s *server) handleVNC(w http.ResponseWriter, r *http.Request) {
	room := s.room(r.PathValue("id"))
	if room == nil || !virtualDisplay { // без виртуальных экранов панель показывает трансляцию кадров
		http.NotFound(w, r)
		return
	}
	if err := room.disp.ensure(); err != nil {
		httpError(w, http.StatusInternalServerError, "экран комнаты не поднялся: %v", err)
		return
	}
	room.disp.watch(1)
	defer room.disp.watch(-1)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", room.disp.wsPort())})
	r.URL.Path = "/" + r.PathValue("path")
	r.URL.RawPath = ""
	proxy.ServeHTTP(w, r)
}

func (s *server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var req settings
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.MaxParallel < 1 || req.MaxParallel > 8 {
			httpError(w, http.StatusBadRequest, "одновременно — от 1 до 8 комнат")
			return
		}
		s.mu.Lock()
		s.settings = req
		data, _ := json.MarshalIndent(s.settings, "", "  ")
		s.mu.Unlock()
		writeFileAtomic(filepath.Join(s.dataDir, "settings.json"), data)
		s.slots.setMax(req.MaxParallel)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.settings)
}

// ---------- шаблоны игр ----------

func (s *server) handleTemplates(w http.ResponseWriter, r *http.Request) {
	type view struct {
		GameTemplate
		Learning []Learning `json:"learning"`
	}
	var out []view
	for _, t := range s.games.all() {
		out = append(out, view{t, s.games.learning(t.ID)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleTemplateSave(w http.ResponseWriter, r *http.Request) {
	var t GameTemplate
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&t); err != nil {
		httpError(w, http.StatusBadRequest, "некорректный шаблон: %v", err)
		return
	}
	t.Name = strings.TrimSpace(t.Name)
	u, err := url.Parse(strings.TrimSpace(t.URL))
	if t.Name == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		httpError(w, http.StatusBadRequest, "нужны название и ссылка вида https://...")
		return
	}
	t.URL = u.String()
	t.Program = programByID(t.Program).ID
	if t.SessionMin < 1 || t.SessionMin > 480 {
		t.SessionMin = 60
	}
	if t.SessionMax < t.SessionMin || t.SessionMax > 480 {
		t.SessionMax = 0 // фиксированная длительность
	}
	if t.Loop {
		t.NoAds = true
	}
	if id := r.PathValue("id"); id != "" {
		t.ID = id
		t, err = s.games.update(t)
	} else {
		t, err = s.games.create(t)
	}
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *server) handleTemplateDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.games.remove(r.PathValue("id")); err != nil {
		httpError(w, http.StatusNotFound, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) handleTemplateReset(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.games.get(r.PathValue("id")); !ok {
		httpError(w, http.StatusNotFound, "шаблон не найден")
		return
	}
	s.games.resetLearning(r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---------- прогоны ----------

// loadJobs подхватывает прошлые прогоны из runs/*/meta.json.
func (s *server) loadJobs() {
	first := s.firstRoom()
	latest := map[string]*Job{} // id цикла → его последний круг (любой статус)
	interrupted := map[*Job]bool{}
	metas, _ := filepath.Glob(filepath.Join(s.runsDir, "*", "meta.json"))
	for _, p := range metas {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var j Job
		if json.Unmarshal(data, &j) != nil {
			continue
		}
		if j.RoomID == "" && first != nil { // прогоны, сделанные до появления комнат
			j.RoomID = first.ID
		}
		jp := &j
		if j.active() {
			j.Status = statusStopped
			j.Error = "прервано перезапуском сервиса"
			interrupted[jp] = true
		}
		if j.Loop {
			id := cmp.Or(j.LoopID, j.ID)
			if prev := latest[id]; prev == nil || j.Created.After(prev.Created) {
				latest[id] = jp
			}
		}
		j.Waiting = false
		s.jobs[j.ID] = jp
	}
	for j := range interrupted {
		s.save(j) // иначе при следующем старте он снова считался бы идущим
	}
	// Циклы, прерванные перезапуском сервиса или перезагрузкой сервера, продолжаются со следующего круга —
	// если прерван последний круг цикла или перезапуск пришёлся на паузу между кругами (последний круг
	// завершился сам недавно: сам по себе цикл не кончается, только «Стопом»).
	for _, j := range latest {
		inPause := j.Status != statusStopped && j.Finished != nil && time.Since(*j.Finished) < 10*time.Minute
		if !interrupted[j] && !inPause {
			continue
		}
		room := s.room(j.RoomID)
		if room == nil {
			continue
		}
		if n, err := s.enqueue(room, nextRound(j)); err != nil {
			log.Printf("%s: цикл не продолжен после перезапуска: %v", j.ID, err)
		} else {
			log.Printf("цикл «%s» в комнате «%s» продолжен после перезапуска: %s", j.TemplateName, room.Name, n.ID)
		}
	}
	s.resumeAfterRestart() // перезапуск кнопкой: прогоны остановлены аккуратно, список — в data/restart.json
}

// nextRound — следующий круг цикла с теми же настройками.
func nextRound(j *Job) *Job {
	n := *j
	n.Round, n.Started, n.Finished, n.Error, n.SessionPlan = j.Round+1, nil, nil, "", 0
	n.ConsoleErrors, n.LoadMs, n.AdsShown, n.AdsClosed, n.AdsStuck, n.BotActions = 0, 0, 0, 0, 0, 0
	n.GameLang = ""
	n.stopRequested, n.Waiting = false, false
	if n.LoopID == "" {
		n.LoopID = j.ID
	}
	return &n
}

func (s *server) save(j *Job) {
	s.mu.Lock()
	data, _ := json.MarshalIndent(j, "", "  ")
	s.mu.Unlock()
	os.WriteFile(filepath.Join(s.runsDir, j.ID, "meta.json"), data, 0o644)
}

func (s *server) runJob(room *Room, j *Job) {
	s.mu.Lock()
	if j.Status != statusQueued {
		s.mu.Unlock()
		return
	}
	j.Waiting = true
	s.mu.Unlock()

	if !s.slots.acquire(j.stop) { // остановили, пока ждали свободного места
		s.mu.Lock()
		j.Waiting, j.Status = false, statusStopped
		s.mu.Unlock()
		s.save(j)
		return
	}
	defer s.slots.release()

	s.mu.Lock()
	if j.Status != statusQueued {
		s.mu.Unlock()
		return
	}
	j.Waiting, j.Status = false, statusRunning
	now := time.Now()
	j.Started = &now
	j.SessionPlan = j.SessionMin
	if j.SessionMax > j.SessionMin { // случайная длительность — своя для каждого прогона и круга
		j.SessionPlan = j.SessionMin + rand.IntN(j.SessionMax-j.SessionMin+1)
	}
	s.mu.Unlock()
	s.save(j)

	dir := filepath.Join(s.runsDir, j.ID)
	logFile, err := os.Create(filepath.Join(dir, "run.log"))
	if err != nil {
		log.Printf("%s: %v", j.ID, err)
		return
	}
	lg := log.New(io.MultiWriter(os.Stderr, logFile), "", log.Ltime)

	cfg := s.base
	cfg.URL, cfg.Dir, cfg.Headless = j.URL, dir, j.Headless
	cfg.Session = time.Duration(j.SessionPlan) * time.Minute
	cfg.Repeat = j.Repeat
	cfg.Program = programByID(j.Program)
	cfg.Steps = j.Scenario
	if len(cfg.Steps) == 0 { // без своего сценария работает программа, она сама занимает всю сессию
		cfg.Steps = cfg.Program.scenario()
		cfg.Repeat = false
	}
	cfg.NoAds = j.NoAds
	warpMissing := j.Warp && !s.warpUp(true)
	if j.Warp && !warpMissing {
		cfg.Proxy = s.warpProxy
	}
	var proxyNote string
	var prepErr error
	if j.ProxyID != "" {
		if p, ok := s.proxies.get(j.ProxyID); !ok {
			prepErr = fmt.Errorf("прокси %s удалён из списка", j.ProxyLabel)
		} else if server, user, pass, err := s.proxies.browserServer(p); err != nil {
			prepErr = err
		} else {
			cfg.Proxy, cfg.ProxyUser, cfg.ProxyPass, cfg.Timezone, cfg.ListProxy = server, user, pass, p.Timezone, true
			proxyNote = fmt.Sprintf("прокси %s, внешний IP %s", p.Label(), p.IP)
			if !p.OK {
				proxyNote += " — при последней проверке НЕ работал: " + p.Error
			}
			if j.Locale == "auto" {
				cfg.Locale = countryLocale[p.CC]
				if cfg.Locale == "" {
					cfg.Locale = "en-US"
				}
			}
		}
	}
	if j.Locale != "" && j.Locale != "auto" {
		cfg.Locale = j.Locale
		if cfg.Timezone == "" {
			cfg.Timezone = localeTZ(j.Locale)
		}
	}
	cfg.TemplateID = j.TemplateID
	cfg.Live = room.live
	cfg.Setup = j.Setup
	cfg.Keys = normalizeKeys(j.Keys)

	res := Result{Err: prepErr}
	if !j.Headless && res.Err == nil {
		if err := room.disp.ensure(); err != nil {
			res.Err = fmt.Errorf("экран комнаты не поднялся: %w", err)
		}
		cfg.Display = room.disp.name()
	}
	lg.Printf("комната «%s»%s", room.Name, map[bool]string{true: ", шаблон «" + j.TemplateName + "»", false: ""}[j.TemplateName != ""])
	if j.Loop {
		lg.Printf("гоняю по кругу: круг %d", j.Round)
	}
	if warpMissing {
		if s.warpProxy == "" {
			lg.Print("WARP на этом сервере не настроен — браузер выходит в сеть напрямую")
		} else {
			lg.Printf("WARP не запущен (нет прокси %s) — браузер выходит в сеть напрямую", s.warpProxy)
		}
	}
	if proxyNote != "" {
		lg.Print(proxyNote)
	}
	if cfg.Locale != "" {
		lg.Printf("язык браузера %s, часовой пояс %s", cfg.Locale, cmp.Or(cfg.Timezone, "сервера"))
	}
	if j.SessionMax > j.SessionMin {
		lg.Printf("длительность сессии: %d мин (случайно из %d–%d)", j.SessionPlan, j.SessionMin, j.SessionMax)
	}
	if res.Err == nil {
		res = Run(cfg, lg, j.stop)
	}
	if res.Err != nil {
		lg.Printf("ОШИБКА: %v", res.Err)
	}
	// Цикл через прокси, игра не загрузилась — следующий круг через следующий рабочий прокси из списка.
	// Пока игра грузится, прокси цикла не меняется.
	// Разовый прогон — так же, но не больше 3 повторов подряд; «по разу через каждый» не повторяется:
	// там неудача на прокси — это и есть результат проверки.
	var switchTo *Proxy
	retryOnce := !j.Loop && !j.Batch && j.ProxyTry < 3
	if (j.Loop || retryOnce) && j.ProxyID != "" && res.Err != nil && res.LoadTime == 0 && !res.Stopped && !j.stopRequested {
		if p, ok := s.proxies.nextWorking(j.ProxyID); ok {
			switchTo = &p
			if j.Loop {
				lg.Printf("игра не загрузилась через %s — следующий круг через %s", j.ProxyLabel, p.Label())
			} else {
				lg.Printf("игра не загрузилась через %s — повторяю через %s (попытка %d из 3)", j.ProxyLabel, p.Label(), j.ProxyTry+1)
			}
		} else if j.Loop {
			lg.Print("игра не загрузилась, другого рабочего прокси нет — следующий круг через тот же")
		}
	}
	logFile.Close()

	finished := time.Now()
	s.mu.Lock()
	j.Finished = &finished
	j.ConsoleErrors = res.ConsoleErrors
	j.LoadMs = res.LoadTime.Milliseconds()
	j.AdsShown, j.AdsClosed, j.AdsStuck, j.BotActions = res.AdsShown, res.AdsClosed, res.AdsStuck, res.BotActions
	j.GameLang = res.GameLang
	switch {
	case res.Stopped:
		j.Status = statusStopped
	case res.Err != nil:
		j.Status, j.Error = statusFailed, res.Err.Error()
	case res.ConsoleErrors > 0:
		j.Status = statusErrors
	default:
		j.Status = statusPassed
	}
	_, roomAlive := s.rooms[room.ID]
	next := j.Loop && !j.stopRequested && roomAlive
	s.mu.Unlock()
	s.save(j)

	if !j.Loop && switchTo != nil && roomAlive { // разовый прогон — повтор через другой прокси
		n := nextRound(j)
		n.Round, n.LoopID = j.Round, j.LoopID
		n.ProxyID, n.ProxyLabel, n.ProxyTry = switchTo.ID, switchTo.Label(), j.ProxyTry+1
		time.Sleep(5 * time.Second)
		if _, err := s.enqueue(room, n); err != nil {
			log.Printf("%s: повтор через другой прокси не поставлен: %v", j.ID, err)
		}
	}
	if next { // «гонять по кругу»: тот же прогон заново, пока не нажали «Стоп»
		if res.Err != nil && res.LoadTime == 0 {
			// Игра даже не загрузилась — не долбим сайт без паузы. «Стоп» во время паузы отменяет следующий круг.
			loopID := cmp.Or(j.LoopID, j.ID)
			s.mu.Lock()
			s.paused[loopID] = room.ID
			s.mu.Unlock()
			pause := time.Minute
			if switchTo != nil {
				pause = 10 * time.Second // другой прокси — долго ждать незачем
			}
			time.Sleep(pause)
			s.mu.Lock()
			cancelled := s.pauseStop[loopID]
			delete(s.paused, loopID)
			delete(s.pauseStop, loopID)
			_, roomAlive = s.rooms[room.ID]
			s.mu.Unlock()
			if cancelled || !roomAlive {
				log.Printf("%s: цикл остановлен во время паузы между кругами", j.ID)
				s.prune()
				return
			}
		}
		n := nextRound(j)
		if switchTo != nil {
			n.ProxyID, n.ProxyLabel = switchTo.ID, switchTo.Label()
		}
		if _, err := s.enqueue(room, n); err != nil {
			log.Printf("%s: следующий круг не поставлен: %v", j.ID, err)
		}
	}
	s.prune()
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	room := r.URL.Query().Get("room")
	s.mu.Lock()
	list := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		if room != "" && j.RoomID != room {
			continue
		}
		c := *j
		c.Scenario = nil
		list = append(list, c)
	}
	s.mu.Unlock()
	sort.Slice(list, func(a, b int) bool { return list[a].Created.After(list[b].Created) })
	writeJSON(w, http.StatusOK, list[:min(len(list), 100)])
}

func (s *server) handleCreate(w http.ResponseWriter, r *http.Request) {
	room := s.firstRoom()
	if id := r.PathValue("id"); id != "" {
		room = s.room(id)
	}
	if room == nil {
		httpError(w, http.StatusNotFound, "комната не найдена")
		return
	}
	var req struct {
		URL        string          `json:"url"`
		Scenario   json.RawMessage `json:"scenario"`
		Setup      json.RawMessage `json:"setup"`
		Keys       string          `json:"keys"`
		Headless   bool            `json:"headless"`
		Program    string          `json:"program"`
		Session    *int            `json:"sessionMinutes"`    // по умолчанию 60
		SessionMax int             `json:"sessionMaxMinutes"` // 0 или = sessionMinutes — фиксированная длительность
		Repeat     *bool           `json:"repeat"`            // по умолчанию true
		NoAds      bool            `json:"noAds"`
		Warp       bool            `json:"warp"`
		ProxyID    string          `json:"proxyId"` // id из списка, «random» — случайный рабочий, «each» — по разу через каждый рабочий
		Locale     string          `json:"locale"`  // ru-RU, en-US… или «auto» — по стране прокси
		Loop       bool            `json:"loop"`
		TemplateID string          `json:"templateId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "некорректный запрос: %v", err)
		return
	}
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		httpError(w, http.StatusBadRequest, "нужна ссылка вида https://...")
		return
	}
	var steps, setup []Step
	if raw := strings.TrimSpace(string(req.Scenario)); raw != "" && raw != "null" {
		if err := json.Unmarshal(req.Scenario, &steps); err != nil {
			httpError(w, http.StatusBadRequest, "сценарий: %v", err)
			return
		}
	}
	if raw := strings.TrimSpace(string(req.Setup)); raw != "" && raw != "null" {
		if err := json.Unmarshal(req.Setup, &setup); err != nil {
			httpError(w, http.StatusBadRequest, "подготовка: %v", err)
			return
		}
	}
	sessionMin, repeat := 60, true
	if req.Session != nil {
		sessionMin = *req.Session
	}
	if sessionMin < 1 || sessionMin > 480 {
		httpError(w, http.StatusBadRequest, "длительность сессии — от 1 до 480 минут")
		return
	}
	if req.SessionMax != 0 && (req.SessionMax < sessionMin || req.SessionMax > 480) {
		httpError(w, http.StatusBadRequest, "верхняя граница сессии — от %d до 480 минут", sessionMin)
		return
	}
	if req.Repeat != nil {
		repeat = *req.Repeat
	}
	if req.Loop && !req.NoAds {
		httpError(w, http.StatusBadRequest, "«гонять по кругу» работает только вместе с «без рекламы»")
		return
	}
	var tplName string
	if req.TemplateID != "" {
		t, ok := s.games.get(req.TemplateID)
		if !ok {
			httpError(w, http.StatusBadRequest, "шаблон не найден")
			return
		}
		tplName = t.Name
	}
	if req.Locale == "auto" && req.ProxyID == "" {
		httpError(w, http.StatusBadRequest, "язык «по стране прокси» — только вместе с прокси")
		return
	}
	if req.Locale != "" && req.Locale != "auto" && localeTZ(req.Locale) == "" {
		httpError(w, http.StatusBadRequest, "неизвестный язык браузера %s", req.Locale)
		return
	}
	// Прокси выбирается один раз при запуске: цикл весь идёт через один и тот же прокси.
	var chosen []Proxy
	switch req.ProxyID {
	case "":
	case "random":
		p, ok := s.proxies.random()
		if !ok {
			httpError(w, http.StatusBadRequest, "нет рабочих прокси — проверь список в разделе «Прокси»")
			return
		}
		chosen = []Proxy{p}
	case "each":
		if req.Loop {
			httpError(w, http.StatusBadRequest, "«по разу через каждый прокси» — разовая проверка, без «гонять по кругу»")
			return
		}
		chosen = s.proxies.working()
		if len(chosen) == 0 {
			httpError(w, http.StatusBadRequest, "нет рабочих прокси — проверь список в разделе «Прокси»")
			return
		}
		rand.Shuffle(len(chosen), func(a, b int) { chosen[a], chosen[b] = chosen[b], chosen[a] }) // очередь — в случайном порядке
	default:
		p, ok := s.proxies.get(req.ProxyID)
		if !ok {
			httpError(w, http.StatusBadRequest, "прокси не найден в списке")
			return
		}
		chosen = []Proxy{p}
	}
	if req.Warp && !s.warpUp(false) { // WARP не запущен — галочка из старого шаблона ничего не значит
		req.Warp = false
	}
	if len(chosen) > 0 && req.Warp {
		httpError(w, http.StatusBadRequest, "выбери что-то одно: WARP или прокси")
		return
	}

	mk := func(p *Proxy) *Job {
		j := &Job{
			URL: u.String(), Scenario: steps, Setup: setup, Keys: strings.TrimSpace(req.Keys), Headless: req.Headless, Program: programByID(req.Program).ID,
			SessionMin: sessionMin, SessionMax: req.SessionMax, Repeat: repeat, NoAds: req.NoAds, Warp: req.Warp, Loop: req.Loop, Round: 1,
			TemplateID: req.TemplateID, TemplateName: tplName, Locale: req.Locale, Batch: req.ProxyID == "each",
		}
		if p != nil {
			j.ProxyID, j.ProxyLabel = p.ID, p.Label()
		}
		return j
	}
	if len(chosen) == 0 {
		chosen = []Proxy{{}}
	}
	var first *Job
	for i := range chosen {
		var p *Proxy
		if chosen[i].ID != "" {
			p = &chosen[i]
		}
		j, err := s.enqueue(room, mk(p))
		if err != nil {
			if first == nil {
				httpError(w, http.StatusServiceUnavailable, "%v", err)
				return
			}
			break
		}
		if first == nil {
			first = j
		}
	}
	writeJSON(w, http.StatusCreated, struct {
		*Job
		Queued int `json:"queued"` // сколько прогонов поставлено (для «по разу через каждый прокси»)
	}{first, len(chosen)})
}

// enqueue ставит прогон в очередь комнаты: назначает id, создаёт папку, сохраняет meta.json.
func (s *server) enqueue(room *Room, j *Job) (*Job, error) {
	now := time.Now()
	j.Status, j.Created, j.stop, j.RoomID = statusQueued, now, make(chan struct{}), room.ID
	s.mu.Lock()
	j.ID = now.Format("20060102-150405")
	for n := 2; s.jobs[j.ID] != nil; n++ {
		j.ID = fmt.Sprintf("%s-%d", now.Format("20060102-150405"), n)
	}
	if j.Loop && j.LoopID == "" {
		j.LoopID = j.ID
	}
	s.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(s.runsDir, j.ID), 0o755); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.jobs[j.ID] = j
	s.mu.Unlock()
	select {
	case room.queue <- j:
	default:
		s.mu.Lock()
		delete(s.jobs, j.ID)
		s.mu.Unlock()
		os.RemoveAll(filepath.Join(s.runsDir, j.ID))
		return nil, fmt.Errorf("очередь комнаты переполнена, попробуй позже")
	}
	s.save(j)
	return j, nil
}

// keepRuns — сколько последних прогонов хранить: при «гонять по кругу» их становится много.
const keepRuns = 500

// prune удаляет самые старые завершённые прогоны сверх keepRuns.
func (s *server) prune() {
	s.mu.Lock()
	var done []*Job
	for _, j := range s.jobs {
		if !j.active() {
			done = append(done, j)
		}
	}
	sort.Slice(done, func(a, b int) bool { return done[a].Created.Before(done[b].Created) })
	var drop []string
	for len(done) > keepRuns {
		drop = append(drop, done[0].ID)
		delete(s.jobs, done[0].ID)
		done = done[1:]
	}
	s.mu.Unlock()
	for _, id := range drop {
		os.RemoveAll(filepath.Join(s.runsDir, id))
	}
}

func (s *server) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	j, ok := s.jobs[id]
	var c Job
	chain, paused := "", false
	if ok {
		c = *j
		if a := s.chainActive(j); a != nil {
			chain = a.ID
		}
		_, paused = s.paused[cmp.Or(j.LoopID, j.ID)]
		paused = paused && j.Loop && !s.pauseStop[cmp.Or(j.LoopID, j.ID)]
	}
	s.mu.Unlock()
	if !ok {
		httpError(w, http.StatusNotFound, "прогон не найден")
		return
	}
	dir := filepath.Join(s.runsDir, id)
	var shots []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".png") || strings.HasSuffix(e.Name(), ".jpg") {
			shots = append(shots, e.Name())
		}
	}
	slices.Sort(shots)
	writeJSON(w, http.StatusOK, map[string]any{
		"job":         c,
		"chainActive": chain,  // идущий круг того же цикла (для кнопки «Остановить цикл»)
		"loopPaused":  paused, // цикл ждёт минуту перед следующим кругом
		"screenshots": shots,
		"log":         tail(filepath.Join(dir, "run.log"), 64<<10),
		"console":     tail(filepath.Join(dir, "console.log"), 64<<10),
	})
}

// chainActive — идущий или ждущий круг того же цикла, что и j (j может быть уже завершённым кругом).
// Вызывать под s.mu.
func (s *server) chainActive(j *Job) *Job {
	if j == nil || !j.Loop {
		return nil
	}
	var best *Job
	for _, o := range s.jobs {
		if !o.Loop || !o.active() || o.stop == nil {
			continue
		}
		same := j.LoopID != "" && o.LoopID == j.LoopID
		if j.LoopID == "" || o.LoopID == "" { // циклы, запущенные до появления loopId
			same = same || (o.URL == j.URL && o.Program == j.Program && o.RoomID == j.RoomID && !o.Created.Before(j.Created))
		}
		if same && (best == nil || o.Created.After(best.Created)) {
			best = o
		}
	}
	return best
}

func (s *server) handleStop(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j, ok := s.jobs[r.PathValue("id")]
	// Завершённый круг цикла — останавливаем текущий круг этого цикла.
	if ok && !j.active() {
		if a := s.chainActive(j); a != nil {
			j = a
		} else if _, p := s.paused[cmp.Or(j.LoopID, j.ID)]; p && j.Loop {
			s.pauseStop[cmp.Or(j.LoopID, j.ID)] = true // цикл в паузе между кругами
		}
	}
	// у прогонов, загруженных с диска, канала нет — они уже завершены
	active := ok && j.stop != nil && !j.stopRequested
	if active {
		j.stopRequested = true
		close(j.stop)
		if j.Status == statusQueued {
			j.Status = statusStopped
		}
	}
	s.mu.Unlock()
	if !ok {
		httpError(w, http.StatusNotFound, "прогон не найден")
		return
	}
	if active {
		s.save(j)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func tail(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > limit {
		f.Seek(-limit, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	return string(data)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, code int, format string, args ...any) {
	writeJSON(w, code, map[string]string{"error": fmt.Sprintf(format, args...)})
}
