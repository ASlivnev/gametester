package main

import (
	"bufio"
	"bytes"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Ресурсы сервера для панели («мини-htop»): CPU, память, подкачка, диск, нагрузка,
// сколько ест каждая комната и топ процессов. Читается из /proc раз в 3 секунды.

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
	At        time.Time   `json:"at"`
	Cores     int         `json:"cores"`
	CPU       float64     `json:"cpu"` // % всех ядер
	Load      [3]float64  `json:"load"`
	MemTotal  int         `json:"memTotalMb"`
	MemUsed   int         `json:"memUsedMb"` // без кэша, который система отдаст при нехватке
	SwapTotal int         `json:"swapTotalMb"`
	SwapUsed  int         `json:"swapUsedMb"`
	DiskTotal int         `json:"diskTotalMb"`
	DiskUsed  int         `json:"diskUsedMb"`
	Rooms     []roomUsage `json:"rooms"`
	Top       []procInfo  `json:"top"`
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
}

func newSysMonitor(displays func() map[int]string, roomName func(string) string) *sysMonitor {
	m := &sysMonitor{prevProc: map[int]uint64{}, users: readUsers(), displays: displays, roomName: roomName}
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
	return m.stats
}

const clkTck = 100 // USER_HZ на Linux

func (m *sysMonitor) sample() {
	now := time.Now()
	st := sysStats{At: now, Cores: numCPU()}

	// CPU всего сервера
	if total, idle, ok := readCPU(); ok {
		if m.prevCPU[0] > 0 && total > m.prevCPU[0] {
			st.CPU = 100 * (1 - float64(idle-m.prevCPU[1])/float64(total-m.prevCPU[0]))
		}
		m.prevCPU = [2]uint64{total, idle}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		for i := 0; i < 3 && i < len(f); i++ {
			st.Load[i], _ = strconv.ParseFloat(f[i], 64)
		}
	}
	mem := readMeminfo()
	st.MemTotal = mem["MemTotal"] / 1024
	st.MemUsed = (mem["MemTotal"] - mem["MemAvailable"]) / 1024
	st.SwapTotal = mem["SwapTotal"] / 1024
	st.SwapUsed = (mem["SwapTotal"] - mem["SwapFree"]) / 1024
	var fs syscall.Statfs_t
	if syscall.Statfs("/", &fs) == nil {
		st.DiskTotal = int(fs.Blocks * uint64(fs.Bsize) / (1 << 20))
		st.DiskUsed = int((fs.Blocks - fs.Bavail) * uint64(fs.Bsize) / (1 << 20))
	}

	// Процессы
	dt := now.Sub(m.prevAt).Seconds()
	displays := m.displays()
	rooms := map[string]*roomUsage{}
	cur := map[int]uint64{}
	var procs []procInfo
	type pinfo struct {
		ppid  int
		room  string // своя метка комнаты (DISPLAY, Xvfb :N…)
		cpu   float64
		memKB int
	}
	all := map[int]*pinfo{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", e.Name())
		name, ticks, ppid, ok := readProcStat(dir)
		if !ok {
			continue
		}
		cur[pid] = ticks
		var cpu float64
		if prev, ok := m.prevProc[pid]; ok && dt > 0 && ticks >= prev {
			cpu = 100 * float64(ticks-prev) / clkTck / dt
		}
		rss, uid := readStatus(dir)
		procs = append(procs, procInfo{PID: pid, Name: name, User: m.users[uid], CPU: cpu, MemMB: rss / 1024})
		pi := &pinfo{ppid: ppid, room: roomOf(dir, displays), cpu: cpu, memKB: rss}
		if pi.room != "" || ppid > 1 { // память считаем честно (PSS) только там, где это может пригодиться
			if pss := readPSS(dir); pss > 0 {
				pi.memKB = pss
			}
		}
		all[pid] = pi
	}
	// Чей процесс: своя метка или метка ближайшего предка. Дочерние процессы Chromium (отрисовка, GPU)
	// не наследуют DISPLAY, но их предок — браузер комнаты.
	var resolve func(pid, depth int) string
	resolve = func(pid, depth int) string {
		p := all[pid]
		if p == nil || depth > 20 {
			return ""
		}
		if p.room != "" {
			return p.room
		}
		return resolve(p.ppid, depth+1)
	}
	for pid, p := range all {
		room := resolve(pid, 0)
		if room == "" {
			continue
		}
		u := rooms[room]
		if u == nil {
			u = &roomUsage{RoomID: room, Name: m.roomName(room)}
			rooms[room] = u
		}
		u.CPU += p.cpu
		u.MemMB += p.memKB / 1024
		u.Procs++
	}
	sort.Slice(procs, func(a, b int) bool {
		if procs[a].CPU != procs[b].CPU {
			return procs[a].CPU > procs[b].CPU
		}
		return procs[a].MemMB > procs[b].MemMB
	})
	st.Top = procs[:min(len(procs), 8)]
	for _, u := range rooms {
		st.Rooms = append(st.Rooms, *u)
	}
	sort.Slice(st.Rooms, func(a, b int) bool { return st.Rooms[a].MemMB > st.Rooms[b].MemMB })

	m.mu.Lock()
	m.prevProc, m.prevAt, m.stats = cur, now, st
	m.mu.Unlock()
}

func numCPU() int {
	b, _ := os.ReadFile("/proc/cpuinfo")
	n := bytes.Count(b, []byte("\nprocessor"))
	if bytes.HasPrefix(b, []byte("processor")) {
		n++
	}
	return max(n, 1)
}

func readCPU() (total, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return
	}
	fields := strings.Fields(sc.Text())[1:]
	for i, v := range fields {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle + iowait
			idle += n
		}
	}
	return total, idle, true
}

func readMeminfo() map[string]int {
	out := map[string]int{}
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) > 0 {
			out[k], _ = strconv.Atoi(f[0])
		}
	}
	return out
}

// readProcStat — имя, суммарное время CPU (utime+stime) и родитель из /proc/<pid>/stat.
func readProcStat(dir string) (string, uint64, int, bool) {
	b, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return "", 0, 0, false
	}
	s := string(b)
	l, r := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if l < 0 || r < l {
		return "", 0, 0, false
	}
	f := strings.Fields(s[r+1:])
	if len(f) < 13 {
		return "", 0, 0, false
	}
	ppid, _ := strconv.Atoi(f[1])
	ut, _ := strconv.ParseUint(f[11], 10, 64)
	st, _ := strconv.ParseUint(f[12], 10, 64)
	return s[l+1 : r], ut + st, ppid, true
}

func readStatus(dir string) (rssKB int, uid string) {
	b, err := os.ReadFile(dir + "/status")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			if f := strings.Fields(line); len(f) > 1 {
				rssKB, _ = strconv.Atoi(f[1])
			}
		} else if strings.HasPrefix(line, "Uid:") {
			if f := strings.Fields(line); len(f) > 1 {
				uid = f[1]
			}
		}
	}
	return
}

// readPSS — PSS процесса в КБ (доступен только для своих процессов; иначе 0).
func readPSS(dir string) int {
	b, err := os.ReadFile(dir + "/smaps_rollup")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "Pss:") {
			if f := strings.Fields(line); len(f) > 1 {
				n, _ := strconv.Atoi(f[1])
				return n
			}
		}
	}
	return 0
}

// roomOf — комната процесса: DISPLAY=:N в окружении (Chromium комнаты) или «:N» в командной строке (Xvfb, x11vnc).
func roomOf(dir string, displays map[int]string) string {
	if len(displays) == 0 {
		return ""
	}
	if env, err := os.ReadFile(dir + "/environ"); err == nil {
		for _, kv := range bytes.Split(env, []byte{0}) {
			if bytes.HasPrefix(kv, []byte("DISPLAY=:")) {
				if n, err := strconv.Atoi(string(kv[len("DISPLAY=:"):])); err == nil {
					return displays[n]
				}
			}
		}
	}
	if cmd, err := os.ReadFile(dir + "/cmdline"); err == nil {
		args := bytes.Split(cmd, []byte{0})
		if len(args) > 0 && (bytes.HasSuffix(args[0], []byte("Xvfb")) || bytes.HasSuffix(args[0], []byte("x11vnc"))) {
			for _, a := range args {
				if bytes.HasPrefix(a, []byte(":")) {
					if n, err := strconv.Atoi(string(a[1:])); err == nil {
						return displays[n]
					}
				}
			}
		}
		// websockify комнаты: слушает 127.0.0.1:(16000+N)
		if len(args) > 0 && bytes.Contains(cmd, []byte("websockify")) {
			for _, a := range args {
				if _, port, ok := strings.Cut(string(a), "127.0.0.1:"); ok {
					if p, err := strconv.Atoi(port); err == nil && p >= 16000 {
						return displays[p-16000]
					}
				}
			}
		}
	}
	return ""
}

// rebootCmd — перезагрузка сервера. Сервис работает не от root, поэтому нужна строка в sudoers:
// gametest ALL=(root) NOPASSWD: /usr/bin/systemctl reboot
var rebootCmd = []string{"sudo", "-n", "/usr/bin/systemctl", "reboot"}

// handleReboot перезагружает сервер. Прерванные циклы после загрузки продолжит loadJobs.
func (s *server) handleReboot(w http.ResponseWriter, r *http.Request) {
	check := append([]string{"sudo", "-n", "-l"}, rebootCmd[2:]...)
	if out, err := exec.Command(check[0], check[1:]...).CombinedOutput(); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "сервису не разрешена перезагрузка (нужна строка в sudoers): " + strings.TrimSpace(string(out)),
		})
		return
	}
	log.Printf("перезагрузка сервера по кнопке в панели (%s)", r.Header.Get("X-Real-IP"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go func() {
		time.Sleep(time.Second) // ответ успевает уйти в браузер
		if out, err := exec.Command(rebootCmd[0], rebootCmd[1:]...).CombinedOutput(); err != nil {
			log.Printf("перезагрузка не удалась: %v %s", err, out)
		}
	}()
}

func readUsers() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) > 2 {
			out[f[2]] = f[0]
		}
	}
	return out
}
