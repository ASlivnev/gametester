package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// display — виртуальный экран комнаты: Xvfb :N + x11vnc (127.0.0.1:vncPort) + websockify/noVNC (127.0.0.1:wsPort).
// Поднимается по требованию (игра в комнате или кто-то смотрит) и гасится после простоя,
// чтобы сотня пустых комнат не ела память.
type display struct {
	num int

	mu       sync.Mutex
	procs    []*exec.Cmd
	lastUse  time.Time
	watchers int // открытые соединения живого просмотра
}

func (d *display) name() string { return fmt.Sprintf(":%d", d.num) }
func (d *display) vncPort() int { return 15000 + d.num }
func (d *display) wsPort() int  { return 16000 + d.num }

func (d *display) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.procs) > 0
}

// ensure поднимает экран, если он ещё не запущен.
func (d *display) ensure() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastUse = time.Now()
	if len(d.procs) > 0 {
		return nil
	}
	start := func(name string, args ...string) (*exec.Cmd, error) {
		cmd := exec.Command(name, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = append(os.Environ(), "DISPLAY="+d.name())
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		go cmd.Wait() // не оставляем зомби
		return cmd, nil
	}
	x, err := start("Xvfb", d.name(), "-screen", "0", "1280x820x24", "-nolisten", "tcp", "-ac")
	if err != nil {
		return err
	}
	d.procs = append(d.procs, x)
	sock := fmt.Sprintf("/tmp/.X11-unix/X%d", d.num)
	for i := 0; i < 50; i++ { // ждём, пока Xvfb откроет сокет
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	vnc, err := start("x11vnc", "-display", d.name(), "-localhost", "-rfbport", fmt.Sprint(d.vncPort()),
		"-forever", "-shared", "-nopw", "-quiet")
	if err != nil {
		d.stopLocked()
		return err
	}
	d.procs = append(d.procs, vnc)
	ws, err := start("websockify", "--web", "/usr/share/novnc",
		fmt.Sprintf("127.0.0.1:%d", d.wsPort()), fmt.Sprintf("127.0.0.1:%d", d.vncPort()))
	if err != nil {
		d.stopLocked()
		return err
	}
	d.procs = append(d.procs, ws)
	time.Sleep(300 * time.Millisecond) // websockify и x11vnc начинают слушать не мгновенно
	log.Printf("экран %s поднят (vnc %d, ws %d)", d.name(), d.vncPort(), d.wsPort())
	return nil
}

func (d *display) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopLocked()
}

func (d *display) stopLocked() {
	if len(d.procs) == 0 {
		return
	}
	for i := len(d.procs) - 1; i >= 0; i-- {
		if p := d.procs[i].Process; p != nil {
			syscall.Kill(-p.Pid, syscall.SIGTERM)
		}
	}
	d.procs = nil
	log.Printf("экран %s погашен", d.name())
}

func (d *display) watch(delta int) {
	d.mu.Lock()
	d.watchers += delta
	d.lastUse = time.Now()
	d.mu.Unlock()
}

// idle — экраном давно никто не пользуется и никто не смотрит.
func (d *display) idle(after time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.procs) > 0 && d.watchers == 0 && time.Since(d.lastUse) > after
}

func (d *display) touch() {
	d.mu.Lock()
	d.lastUse = time.Now()
	d.mu.Unlock()
}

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
