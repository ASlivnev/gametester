//go:build !linux && !windows

package main

import (
	"errors"
	"runtime"
	"time"
)

// Прочие системы (macOS — для разработки): только число ядер, без чтения нагрузки.

func (m *sysMonitor) sample() {
	m.mu.Lock()
	m.stats = sysStats{At: time.Now(), Cores: runtime.NumCPU()}
	m.mu.Unlock()
}

func readUsers() map[string]string { return map[string]string{} }

func rebootCheck() error {
	return errors.New("перезагрузка из панели есть только на Linux-сервере")
}
func rebootNow() error { return rebootCheck() }
