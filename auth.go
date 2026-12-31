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
func withAuth(addr, dataDir, spec string, h http.Handler) (http.Handler, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("адрес панели %q: %w", addr, err)
	}
	if isLoopbackHost(host) && spec == "" {
		return h, nil
	}
	creds, where, err := loadCreds(dataDir, spec)
	if err != nil {
		return nil, err
	}
	for _, u := range panelURLs(host, port) {
		log.Printf("панель в сети: %s (логин %s, пароль %s — %s)", u, creds.User, creds.Pass, where)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rh, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && isLoopbackHost(rh) {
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
	}), nil
}

func loadCreds(dataDir, spec string) (authCreds, string, error) {
	if spec != "" {
		user, pass, ok := strings.Cut(spec, ":")
		if !ok || user == "" || pass == "" {
			return authCreds{}, "", errors.New("-auth: нужно логин:пароль")
		}
		return authCreds{user, pass}, "задан флагом -auth", nil
	}
	path := filepath.Join(dataDir, "auth.json")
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

// panelURLs — по каким адресам панель видна с других устройств: для 0.0.0.0 — все адреса компьютера в локальной сети.
func panelURLs(host, port string) []string {
	if host != "" && host != "0.0.0.0" && host != "::" {
		return []string{"http://" + net.JoinHostPort(host, port) + "/"}
	}
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, "http://"+net.JoinHostPort(ipn.IP.String(), port)+"/")
	}
	return out
}
