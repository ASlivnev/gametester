package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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

// restartFile — что продолжить после перезапуска: id прогонов, которые шли или ждали в очереди.
const restartFile = "restart.json"

func (s *server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if err := s.prepareRestart(); err != nil {
		httpError(w, http.StatusInternalServerError, "не удалось подготовить перезапуск: %v", err)
		return
	}
	log.Printf("перезапуск приложения по кнопке в панели (%s)", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go s.restart()
}

// Записываем снимок до остановки, чтобы не потерять очередь и циклы в паузе.
func (s *server) prepareRestart() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restarting {
		return fmt.Errorf("перезапуск уже идёт")
	}
	var ids []string
	if s.settings.AutoRestart {
		for _, j := range s.jobs {
			if j.resumable() {
				ids = append(ids, j.ID)
			}
		}
	}
	data, _ := json.Marshal(ids)
	if err := writeFileAtomic(filepath.Join(s.dataDir, restartFile), data); err != nil {
		return err
	}
	s.restarting = true
	for _, j := range s.jobs {
		if j.stopLocked() {
			s.saveLocked(j)
		}
	}
	return nil
}

func (s *server) readRestartIDs() map[string]bool {
	path := filepath.Join(s.dataDir, restartFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	os.Remove(path)
	var ids []string
	if json.Unmarshal(data, &ids) != nil {
		return nil
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// Под systemd — просто выход (Restart=always); иначе запускаем себя с теми же параметрами.
func (s *server) restart() {
	time.Sleep(500 * time.Millisecond) // ответ успевает уйти в браузер
	defer func() {                     // до возврата доходим только при ошибке запуска нового процесса
		s.mu.Lock()
		s.restarting = false
		os.Remove(filepath.Join(s.dataDir, restartFile))
		s.mu.Unlock()
	}()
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
