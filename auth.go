package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Вход в панель. На сервере панель слушает только 127.0.0.1, а пароль спрашивает nginx. Если панель
// открыта в сеть (например, -serve 0.0.0.0:8090 на своём компьютере, чтобы зайти с телефона), включается
// свой вход по паролю: логин и пароль из -auth логин:пароль или из data/auth.json (создаётся при первом
// запуске со случайным паролем). С самого компьютера (127.0.0.1) пароль не спрашивается.

type authCreds struct {
	User string `json:"user"`
	Pass string `json:"pass"`
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// withAuth оборачивает панель входом по паролю, если она слушает не только 127.0.0.1 (или задан -auth).
// Возвращает и логин с паролем (nil — вход не нужен), чтобы панель могла их показать на самом компьютере.
func withAuth(addr, dataDir, spec string, h http.Handler) (http.Handler, *authCreds, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("адрес панели %q: %w", addr, err)
	}
	if isLoopbackHost(host) && spec == "" {
		return h, nil, nil
	}
	creds, where, err := loadCreds(dataDir, spec)
	if err != nil {
		return nil, nil, err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		log.Printf("Локальный доступ: http://localhost:%s", port)
		ips := lanIPv4s()
		for _, ip := range ips {
			log.Printf("Доступ по сети: http://%s", net.JoinHostPort(ip, port))
		}
		if len(ips) == 0 {
			log.Print("Доступ по сети: адрес в локальной сети не найден — проверьте подключение к роутеру (ipconfig)")
		}
	} else {
		log.Printf("Доступ по сети: http://%s", net.JoinHostPort(host, port))
	}
	log.Printf("Вход с других устройств: логин %s, пароль %s (%s); с этого компьютера — без пароля", creds.User, creds.Pass, where)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fromThisComputer(r) {
			h.ServeHTTP(w, r) // с этого же компьютера — без пароля
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(creds.User)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p), []byte(creds.Pass)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Game Tester", charset="UTF-8"`)
			http.Error(w, "нужен логин и пароль", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}), &creds, nil
}

// fromThisComputer — запрос пришёл с этого же компьютера (127.0.0.1 / ::1).
func fromThisComputer(r *http.Request) bool {
	rh, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && isLoopbackHost(rh)
}

func loadCreds(dataDir, spec string) (authCreds, string, error) {
	path := filepath.Join(dataDir, "auth.json")
	if spec != "" {
		user, pass, ok := strings.Cut(spec, ":")
		if !ok || user == "" || pass == "" {
			return authCreds{}, "", errors.New("-auth: нужно логин:пароль")
		}
		// Запоминаем: дальше этот пароль действует и без флага (в git файл не попадает — data/ в .gitignore).
		c := authCreds{user, pass}
		data, _ := json.MarshalIndent(c, "", "  ")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return authCreds{}, "", fmt.Errorf("не удалось сохранить пароль панели: %w", err)
		}
		return c, "задан флагом -auth и сохранён в " + path, nil
	}
	var c authCreds
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &c) == nil && c.User != "" && c.Pass != "" {
		return c, "из " + path, nil
	}
	c = authCreds{User: "admin", Pass: randomPassword(12)}
	data, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return authCreds{}, "", fmt.Errorf("не удалось сохранить пароль панели: %w", err)
	}
	return c, "создан и сохранён в " + path, nil
}

func randomPassword(n int) string {
	const abc = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789" // без похожих 0/O, 1/l/I
	b := make([]byte, n)
	for i := range b {
		k, _ := rand.Int(rand.Reader, big.NewInt(int64(len(abc))))
		b[i] = abc[k.Int64()]
	}
	return string(b)
}

// virtualIface — имена виртуальных адаптеров и VPN (Windows: «vEthernet (WSL)», «VirtualBox Host-Only Network»,
// «Tailscale», «CloudflareWARP»…; Linux/macOS: docker0, veth…, tun0, utun…). Их адреса с MacBook не открыть.
var virtualIface = []string{
	"vethernet", "hyper-v", "wsl", "virtualbox", "vmware", "vmnet", "vbox", "docker", "br-", "veth", "virbr",
	"tailscale", "zerotier", "wireguard", "wg", "tun", "tap", "utun", "openvpn", "cloudflare", "warp",
	"npcap", "loopback", "bluetooth", "radmin", "hamachi", "nordlynx", "proton", "awdl", "llw", "bridge",
}

// lanIPv4s — адреса компьютера в домашней сети: IPv4 включённых физических адаптеров из частных диапазонов
// (192.168/16, 10/8, 172.16/12), без loopback, 169.254.* (адрес не получен), 100.64/10 (Tailscale и т. п.)
// и без виртуальных адаптеров и VPN. Сервер к ним не привязан (слушает 0.0.0.0) — это только подсказка, куда заходить.
func lanIPv4s() []string {
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := strings.ToLower(ifc.Name)
		skip := false
		for _, v := range virtualIface {
			if strings.HasPrefix(name, v) || (len(v) > 3 && strings.Contains(name, v)) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipn.IP.To4()
			if ip == nil || !ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip) {
				continue
			}
			out = append(out, ip.String())
		}
	}
	return out
}
