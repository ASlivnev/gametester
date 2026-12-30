package main

import (
	"sync"
	"time"
)

// Экран комнаты: на Linux — виртуальный (display_linux.go: Xvfb + VNC, его видно и можно трогать в панели),
// на остальных системах — нет (display_other.go): окно браузера прячется за край экрана,
// а в панели показывается трансляция кадров из браузера.

// slots — сколько комнат могут играть одновременно. Меняется на лету.
type slots struct {
	mu   sync.Mutex
	max  int
	used int
}

// acquire ждёт свободное место. false — прогон остановили, пока ждали.
func (s *slots) acquire(stop <-chan struct{}) bool {
	for {
		s.mu.Lock()
		if s.used < s.max {
			s.used++
			s.mu.Unlock()
			return true
		}
		s.mu.Unlock()
		select {
		case <-stop:
			return false
		case <-time.After(time.Second):
		}
	}
}

func (s *slots) release() {
	s.mu.Lock()
	s.used--
	s.mu.Unlock()
}

func (s *slots) state() (used, max int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, s.max
}

func (s *slots) setMax(n int) {
	s.mu.Lock()
	s.max = n
	s.mu.Unlock()
}

// liveFrame — последний кадр игры в комнате, для миниатюр в обзоре.
type liveFrame struct {
	mu  sync.Mutex
	img []byte
	at  time.Time
}

func (l *liveFrame) set(img []byte) {
	l.mu.Lock()
	l.img, l.at = img, time.Now()
	l.mu.Unlock()
}

func (l *liveFrame) get() ([]byte, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.img, l.at
}
