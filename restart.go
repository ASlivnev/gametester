package main

import (
	"cmp"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"
)

// Перезапуск приложения кнопкой в панели и адреса для подключения с других устройств.

// handleNetwork — как открыть панель: на самом компьютере и с других устройств домашней сети.
// Адреса считаются заново при каждом запросе (DHCP может выдать новый). Пароль — только на самом компьютере.
func (s *server) handleNetwork(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"lan": []string{}}
	host, port, _ := net.SplitHostPort(s.listenAddr)
	if host == "0.0.0.0" || host == "" || host == "::" {
		out["local"] = "http://localhost:" + port
		var lan []string
		for _, ip := range lanIPv4s() {
			lan = append(lan, "http://"+net.JoinHostPort(ip, port))
		}
		if lan != nil {
			out["lan"] = lan
		}
	} else if !isLoopbackHost(host) {
		out["lan"] = []string{"http://" + net.JoinHostPort(host, port)}
	}
	if s.creds != nil {
		out["user"] = s.creds.User
		if fromThisComputer(r) {
			out["pass"] = s.creds.Pass
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// loopActive — у цикла уже есть идущий или ждущий круг.
func (s *server) loopActive(loopID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.jobs {
		if o.Loop && o.active() && o.LoopID == loopID {
			return true
		}
	}
	return false
}

// restartFile — что продолжить после перезапуска: id прогонов, которые шли или ждали в очереди.
const restartFile = "restart.json"

func (s *server) handleRestart(w http.ResponseWriter, r *http.Request) {
	log.Printf("перезапуск приложения по кнопке в панели (%s)", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go s.restart()
}

// restart: запоминает идущие и ждущие прогоны, аккуратно их останавливает (браузеры закрываются),
// и перезапускает процесс. Под systemd (сервер) — просто выход, systemd поднимет сервис сам (Restart=always);
// иначе (Windows, ручной запуск) — запуск самого себя с теми же параметрами в той же консоли.
func (s *server) restart() {
	time.Sleep(500 * time.Millisecond) // ответ успевает уйти в браузер
	s.mu.Lock()
	var ids []string
	for _, j := range s.jobs {
		if j.active() {
			ids = append(ids, j.ID)
		}
	}
	var changed []*Job
	for id := range s.rooms {
		changed = append(changed, s.stopRoomJobsLocked(id)...)
	}
	s.mu.Unlock()
	data, _ := json.Marshal(ids)
	if err := writeFileAtomic(filepath.Join(s.dataDir, restartFile), data); err != nil {
		log.Printf("перезапуск: не удалось запомнить прогоны: %v", err)
	}
	for _, j := range changed {
		s.save(j)
	}
	// Ждём, пока браузеры закроются (до 25 с).
	for i := 0; i < 50; i++ {
		s.mu.Lock()
		running := false
		for _, j := range s.jobs {
			running = running || j.Status == statusRunning
		}
		s.mu.Unlock()
		if !running {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if os.Getenv("INVOCATION_ID") != "" { // запущен systemd
		log.Print("перезапуск: выхожу, systemd запустит сервис снова")
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		log.Printf("перезапуск: %v", err)
		return
	}
	// Сначала новый процесс (он подождёт, пока порт освободится), потом закрываем свой сервер и выходим.
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "GT_RESTARTED=1")
	if err := cmd.Start(); err != nil {
		log.Printf("перезапуск: не удалось запустить %s: %v", exe, err)
		return
	}
	log.Print("перезапуск: новый процесс запущен")
	if s.srv != nil {
		s.srv.Close() // освобождаем порт
	}
	os.Exit(0)
}

// resumeAfterRestart продолжает то, что шло перед перезапуском кнопкой: циклы — следующим кругом,
// разовые прогоны и очередь — заново. Вызывается из loadJobs.
func (s *server) resumeAfterRestart() {
	path := filepath.Join(s.dataDir, restartFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	os.Remove(path)
	var ids []string
	if json.Unmarshal(data, &ids) != nil {
		return
	}
	sort.Slice(ids, func(a, b int) bool { // сначала последние круги — от них и продолжаем
		ja, jb := s.jobs[ids[a]], s.jobs[ids[b]]
		return ja != nil && jb != nil && ja.Created.After(jb.Created)
	})
	loops := map[string]bool{}
	for _, id := range ids {
		j := s.jobs[id]
		if j == nil {
			continue
		}
		room := s.room(j.RoomID)
		if room == nil {
			continue
		}
		n := nextRound(j)
		if j.Loop {
			// От одного цикла — один следующий круг. Цикл мог уже продолжиться обычным путём: если его круг
			// не успел закрыть браузер до выхода, он остался «идёт» и его подхватило продолжение после сбоя.
			if loops[n.LoopID] || s.loopActive(n.LoopID) {
				continue
			}
			loops[n.LoopID] = true
		} else {
			n.Round, n.LoopID = j.Round, j.LoopID
		}
		if nj, err := s.enqueue(room, n); err == nil {
			log.Printf("после перезапуска продолжено: «%s» в комнате «%s» (%s)", cmp.Or(j.TemplateName, j.URL), room.Name, nj.ID)
		}
	}
}
