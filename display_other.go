//go:build !linux

package main

import (
	"sync"
	"time"
)

// virtualDisplay — у комнат нет своего экрана: браузер открывается окном за краем экрана,
// а живой просмотр в панели — трансляция кадров (только смотреть, без управления мышью).
const virtualDisplay = false

type display struct {
	num int

	mu      sync.Mutex
	lastUse time.Time
}

func (d *display) name() string            { return "" }
func (d *display) vncPort() int            { return 0 }
func (d *display) wsPort() int             { return 0 }
func (d *display) running() bool           { return false }
func (d *display) ensure() error           { return nil }
func (d *display) stop()                   {}
func (d *display) watch(int)               {}
func (d *display) idle(time.Duration) bool { return false }
func (d *display) touch()                  {}
