package main

import (
	"log"
	"net/http"
	"runtime"
	"sort"
	"sync"
	"time"
)

// Ресурсы сервера для панели («мини-htop»): CPU, память, подкачка, диск, нагрузка,
// сколько ест каждая комната и топ процессов. Раз в 3 секунды; как читать — своё для каждой ОС
// (system_linux.go — /proc, system_windows.go — функции Windows).

type procInfo struct {
	PID   int     `json:"pid"`
	Name  string  `json:"name"`
	User  string  `json:"user"`
	CPU   float64 `json:"cpu"`   // % одного ядра
	MemMB int     `json:"memMb"` // RSS
}

type roomUsage struct {
	RoomID string  `json:"roomId"`
	Name   string  `json:"name"`
	CPU    float64 `json:"cpu"`   // % одного ядра (сумма процессов комнаты)
	MemMB  int     `json:"memMb"` // PSS: общая память Chromium делится честно, а не считается много раз
	Procs  int     `json:"procs"`
}

type sysStats struct {
	At        time.Time  `json:"at"`
	Cores     int        `json:"cores"`
	CPU       float64    `json:"cpu"` // % всех ядер
	Load      [3]float64 `json:"load"`
	MemTotal  int        `json:"memTotalMb"`
	MemUsed   int        `json:"memUsedMb"` // без кэша, который система отдаст при нехватке
	SwapTotal int        `json:"swapTotalMb"`
	SwapUsed  int        `json:"swapUsedMb"`
	// Windows: выделенная память и её предел (ОЗУ + файл подкачки)
	CommitTotal int         `json:"commitTotalMb,omitempty"`
	CommitUsed  int         `json:"commitUsedMb,omitempty"`
	DiskTotal   int         `json:"diskTotalMb"`
	DiskUsed    int         `json:"diskUsedMb"`
	Rooms       []roomUsage `json:"rooms"`
	Top         []procInfo  `json:"top"`
	OS          string      `json:"os"`        // linux, windows…
	HasLoad     bool        `json:"hasLoad"`   // есть load average (только Linux)
	CanReboot   bool        `json:"canReboot"` // кнопка «Перезагрузить сервер» работает (Linux + sudoers)
}

type sysMonitor struct {
	mu       sync.Mutex
	stats    sysStats
	prevCPU  [2]uint64      // total, idle
	prevProc map[int]uint64 // pid → utime+stime (тики)
	prevAt   time.Time
	users    map[string]string     // uid → имя
	displays func() map[int]string // номер X-экрана → id комнаты
	roomName func(string) string

	canReboot bool
}

func newSysMonitor(displays func() map[int]string, roomName func(string) string) *sysMonitor {
	m := &sysMonitor{prevProc: map[int]uint64{}, users: readUsers(), displays: displays, roomName: roomName, canReboot: rebootCheck() == nil}
	m.sample()
	go func() {
		for range time.Tick(3 * time.Second) {
			m.sample()
		}
	}()
	return m
}

func (m *sysMonitor) get() sysStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.stats
	st.OS, st.CanReboot = runtime.GOOS, m.canReboot
	return st
}

// topProcs — самые прожорливые процессы: сначала по CPU, потом по памяти.
func topProcs(procs []procInfo, n int) []procInfo {
	sort.Slice(procs, func(a, b int) bool {
		if procs[a].CPU != procs[b].CPU {
			return procs[a].CPU > procs[b].CPU
		}
		return procs[a].MemMB > procs[b].MemMB
	})
	return procs[:min(len(procs), n)]
}

// handleReboot перезагружает сервер. Прерванные циклы после загрузки продолжит loadJobs.
func (s *server) handleReboot(w http.ResponseWriter, r *http.Request) {
	if err := rebootCheck(); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("перезагрузка сервера по кнопке в панели (%s)", r.Header.Get("X-Real-IP"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go func() {
		time.Sleep(time.Second) // ответ успевает уйти в браузер
		if err := rebootNow(); err != nil {
			log.Printf("перезагрузка не удалась: %v", err)
		}
	}()
}
