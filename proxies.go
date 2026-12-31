package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Прокси-лист для проверки игры из разных стран и сетей: список, фоновая проверка
// (работает ли, задержка, внешний IP, страна, открываются ли Яндекс Игры) и выбор прокси для прогона.
// Пароли хранятся только на сервере (data/proxies.json, 0600) и в API не отдаются.

type Proxy struct {
	ID       string    `json:"id"`
	Host     string    `json:"host"`
	Port     int       `json:"port"`
	User     string    `json:"user,omitempty"`
	Pass     string    `json:"pass,omitempty"`
	Proto    string    `json:"proto"`          // http или socks5; пусто — ещё не определён
	Want     string    `json:"want,omitempty"` // тип, явно указанный в списке (http:// или socks5://)
	OK       bool      `json:"ok"`
	Checked  time.Time `json:"checked,omitempty"`
	Latency  int       `json:"latencyMs,omitempty"`
	IP       string    `json:"ip,omitempty"` // внешний IP через прокси
	Country  string    `json:"country,omitempty"`
	CC       string    `json:"countryCode,omitempty"`
	City     string    `json:"city,omitempty"`
	Timezone string    `json:"timezone,omitempty"`
	Yandex   bool      `json:"yandex"` // через прокси открываются Яндекс Игры
	Error    string    `json:"error,omitempty"`
	Added    time.Time `json:"added"`
}

func (p *Proxy) addr() string { return net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) }

// Label — как прокси показывать в логе и панели: «1.2.3.4:9362 (RU, Moscow)».
func (p *Proxy) Label() string {
	if p.CC == "" {
		return p.addr()
	}
	if p.City != "" {
		return fmt.Sprintf("%s (%s, %s)", p.addr(), p.CC, p.City)
	}
	return fmt.Sprintf("%s (%s)", p.addr(), p.CC)
}

// public — копия без пароля, для API.
func (p Proxy) public() Proxy {
	p.Pass = ""
	return p
}

const proxyCheckEvery = 5 * time.Minute

type proxyStore struct {
	mu       sync.Mutex
	path     string
	list     []*Proxy
	checking bool
	lastRun  time.Time
	wake     chan struct{}
	relays   map[string]string // id прокси → адрес локального посредника (SOCKS5 с паролем)
}

func newProxyStore(path string) *proxyStore {
	ps := &proxyStore{path: path, wake: make(chan struct{}, 1)}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &ps.list)
	}
	go ps.loop()
	return ps
}

func (ps *proxyStore) saveLocked() {
	data, _ := json.MarshalIndent(ps.list, "", "  ")
	if err := writeFileAtomic(ps.path, data); err == nil {
		os.Chmod(ps.path, 0o600)
	}
}

func (ps *proxyStore) all() (list []Proxy, checking bool, lastRun time.Time) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.list {
		list = append(list, p.public())
	}
	return list, ps.checking, ps.lastRun
}

// get — прокси с паролем (для браузера).
func (ps *proxyStore) get(id string) (Proxy, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.list {
		if p.ID == id {
			return *p, true
		}
	}
	return Proxy{}, false
}

// working — рабочие прокси по порядку списка.
func (ps *proxyStore) working() []Proxy {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out []Proxy
	for _, p := range ps.list {
		if p.OK {
			out = append(out, *p)
		}
	}
	return out
}

// shuffledWorking перемешивает копию списка отдельно для каждого запуска и прохода.
// На стыке проходов не повторяем последний прокси, если есть выбор.
func (ps *proxyStore) shuffledWorking(last string) []Proxy {
	list := ps.working()
	rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	if len(list) > 1 && list[0].ID == last {
		i := 1 + rand.IntN(len(list)-1)
		list[0], list[i] = list[i], list[0]
	}
	return list
}

func proxyIDs(list []Proxy) []string {
	ids := make([]string, len(list))
	for i, p := range list {
		ids[i] = p.ID
	}
	return ids
}

// nextShuffled пропускает удалённые и нерабочие прокси. В истории храним только
// оставшиеся id, чтобы после перезапуска продолжить тот же проход без повторов.
func (ps *proxyStore) nextShuffled(j *Job) Proxy {
	for len(j.ProxyQueue) > 0 {
		id := j.ProxyQueue[0]
		j.ProxyQueue = j.ProxyQueue[1:]
		if p, ok := ps.get(id); ok && p.OK {
			return p
		}
	}
	list := ps.shuffledWorking(j.ProxyID)
	if len(list) == 0 {
		return Proxy{}
	}
	j.ProxyQueue = proxyIDs(list[1:])
	return list[0]
}

// nextWorking — следующий за текущим рабочий прокси по порядку списка (по кругу), не сам текущий.
func (ps *proxyStore) nextWorking(cur string) (Proxy, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	start := 0
	for i, p := range ps.list {
		if p.ID == cur {
			start = i + 1
			break
		}
	}
	for k := 0; k < len(ps.list); k++ {
		p := ps.list[(start+k)%len(ps.list)]
		if p.OK && p.ID != cur {
			return *p, true
		}
	}
	return Proxy{}, false
}

func (ps *proxyStore) random() (Proxy, bool) {
	w := ps.working()
	if len(w) == 0 {
		return Proxy{}, false
	}
	return w[rand.IntN(len(w))], true
}

// add разбирает список (по прокси на строку) и добавляет новые; уже известные не трогает.
func (ps *proxyStore) add(text string) (added int, bad []string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	have := map[string]bool{}
	for _, p := range ps.list {
		have[p.ID] = true
	}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p, err := parseProxy(line)
		if err != nil {
			bad = append(bad, line)
			continue
		}
		if have[p.ID] {
			continue
		}
		have[p.ID] = true
		p.Added = time.Now()
		ps.list = append(ps.list, p)
		added++
	}
	if added > 0 {
		ps.saveLocked()
		ps.kick()
	}
	return added, bad
}

// remove удаляет прокси по id; id == "dead" — все нерабочие (из уже проверенных), "all" — все.
func (ps *proxyStore) remove(id string) int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	keep := ps.list[:0]
	n := 0
	for _, p := range ps.list {
		drop := id == "all" || p.ID == id || (id == "dead" && !p.OK && !p.Checked.IsZero())
		if drop {
			n++
			continue
		}
		keep = append(keep, p)
	}
	ps.list = keep
	ps.saveLocked()
	return n
}

func (ps *proxyStore) kick() {
	select {
	case ps.wake <- struct{}{}:
	default:
	}
}

func (ps *proxyStore) loop() {
	ps.checkAll()
	t := time.NewTicker(proxyCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-ps.wake:
		}
		ps.checkAll()
	}
}

func (ps *proxyStore) checkAll() {
	ps.mu.Lock()
	if ps.checking {
		ps.mu.Unlock()
		return
	}
	ps.checking = true
	todo := make([]Proxy, 0, len(ps.list))
	for _, p := range ps.list {
		todo = append(todo, *p)
	}
	ps.mu.Unlock()

	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, p := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(p Proxy) {
			defer wg.Done()
			defer func() { <-sem }()
			checkProxy(&p)
			ps.mu.Lock()
			for _, cur := range ps.list {
				if cur.ID == p.ID { // за время проверки прокси могли удалить
					cur.Proto, cur.OK, cur.Checked, cur.Latency, cur.Error, cur.Yandex = p.Proto, p.OK, p.Checked, p.Latency, p.Error, p.Yandex
					if p.OK {
						cur.IP, cur.Country, cur.CC, cur.City, cur.Timezone = p.IP, p.Country, p.CC, p.City, p.Timezone
					}
				}
			}
			ps.mu.Unlock()
		}(p)
	}
	wg.Wait()
	ps.mu.Lock()
	ps.checking, ps.lastRun = false, time.Now()
	ps.saveLocked()
	ps.mu.Unlock()
}

// checkProxy: внешний IP и страна через прокси (сначала как HTTP, потом как SOCKS5), затем — открываются ли Яндекс Игры.
func checkProxy(p *Proxy) {
	p.Checked = time.Now()
	// Всегда сначала HTTP (если тип не задан явно в списке): раньше однажды сработавший SOCKS5 закреплялся,
	// и прокси, который умеет оба протокола, после одного сбоя HTTP навсегда считался SOCKS5.
	protos := []string{"http", "socks5"}
	if p.Want == "socks5" {
		protos = []string{"socks5", "http"}
	}
	var lastErr error
	for _, proto := range protos {
		client := proxyClient(p, proto, 15*time.Second)
		start := time.Now()
		info, err := ipInfo(client)
		if err != nil {
			lastErr = err
			continue
		}
		p.Proto, p.OK, p.Error = proto, true, ""
		p.Latency = int(time.Since(start).Milliseconds())
		p.IP, p.Country, p.CC, p.City, p.Timezone = info.Query, info.Country, info.CountryCode, info.City, info.Timezone
		p.Yandex = reachable(proxyClient(p, proto, 25*time.Second), "https://yandex.ru/games/")
		return
	}
	p.OK, p.Yandex = false, false
	p.Error = shortErr(lastErr)
}

type ipAPIResp struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	Country     string `json:"country"`
	CountryCode string `json:"countryCode"`
	City        string `json:"city"`
	Timezone    string `json:"timezone"`
	Query       string `json:"query"`
}

func ipInfo(c *http.Client) (ipAPIResp, error) {
	var r ipAPIResp
	resp, err := c.Get("http://ip-api.com/json/?fields=status,message,country,countryCode,city,timezone,query")
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&r); err != nil {
		return r, fmt.Errorf("ответ проверки IP: %w", err)
	}
	if r.Status != "success" {
		return r, fmt.Errorf("проверка IP: %s", r.Message)
	}
	return r, nil
}

func reachable(c *http.Client, u string) bool {
	resp, err := c.Get(u)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return resp.StatusCode < 500
}

func proxyClient(p *Proxy, proto string, timeout time.Duration) *http.Client {
	tr := &http.Transport{TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout, DisableKeepAlives: true}
	if proto == "socks5" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5Dial(ctx, p, addr, timeout)
		}
	} else {
		pu := &url.URL{Scheme: "http", Host: p.addr()}
		if p.User != "" {
			pu.User = url.UserPassword(p.User, p.Pass)
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// socks5Dial — минимальный SOCKS5-клиент (RFC 1928/1929) с логином и паролем, чтобы не тянуть зависимость.
func socks5Dial(ctx context.Context, p *Proxy, target string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", p.addr())
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(timeout))
	fail := func(err error) (net.Conn, error) { c.Close(); return nil, err }
	method := byte(0x00)
	if p.User != "" {
		method = 0x02
	}
	if _, err := c.Write([]byte{5, 1, method}); err != nil {
		return fail(err)
	}
	b := make([]byte, 2)
	if _, err := io.ReadFull(c, b); err != nil {
		return fail(err)
	}
	if b[0] != 5 || b[1] != method {
		return fail(errors.New("не SOCKS5 или не принят способ входа"))
	}
	if method == 0x02 {
		msg := append([]byte{1, byte(len(p.User))}, p.User...)
		msg = append(append(msg, byte(len(p.Pass))), p.Pass...)
		if _, err := c.Write(msg); err != nil {
			return fail(err)
		}
		if _, err := io.ReadFull(c, b); err != nil {
			return fail(err)
		}
		if b[1] != 0 {
			return fail(errors.New("SOCKS5: неверный логин или пароль"))
		}
	}
	host, portS, _ := net.SplitHostPort(target)
	port, _ := strconv.Atoi(portS)
	req := append([]byte{5, 1, 0, 3, byte(len(host))}, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := c.Write(req); err != nil {
		return fail(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return fail(err)
	}
	if head[1] != 0 {
		return fail(fmt.Errorf("SOCKS5: отказ соединения (код %d)", head[1]))
	}
	skip := 0
	switch head[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return fail(err)
		}
		skip = int(l[0])
	}
	if _, err := io.ReadFull(c, make([]byte, skip+2)); err != nil {
		return fail(err)
	}
	c.SetDeadline(time.Time{})
	return c, nil
}

func shortErr(err error) string {
	if err == nil {
		return "не отвечает"
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "Proxy Authentication Required"), strings.Contains(s, "неверный логин"):
		return "неверный логин или пароль"
	case strings.Contains(s, "timeout"), strings.Contains(s, "deadline exceeded"):
		return "нет ответа (тайм-аут)"
	case strings.Contains(s, "connection refused"):
		return "порт закрыт"
	}
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// parseProxy: «ip:port:логин:пароль», «ip:port», «логин:пароль@ip:port», с необязательным http:// или socks5://.
func parseProxy(line string) (*Proxy, error) {
	p := &Proxy{}
	if scheme, rest, ok := strings.Cut(line, "://"); ok {
		switch strings.ToLower(scheme) {
		case "http", "https":
			p.Proto, p.Want = "http", "http"
		case "socks5", "socks5h", "socks":
			p.Proto, p.Want = "socks5", "socks5"
		default:
			return nil, fmt.Errorf("неизвестная схема %s", scheme)
		}
		line = rest
	}
	if cred, hp, ok := strings.Cut(line, "@"); ok {
		p.User, p.Pass, _ = strings.Cut(cred, ":")
		line = hp
	}
	f := strings.Split(line, ":")
	if len(f) != 2 && len(f) != 4 {
		return nil, errors.New("формат: ip:port:логин:пароль")
	}
	port, err := strconv.Atoi(f[1])
	if err != nil || port < 1 || port > 65535 || f[0] == "" {
		return nil, errors.New("неверный адрес или порт")
	}
	p.Host, p.Port = f[0], port
	if len(f) == 4 {
		p.User, p.Pass = f[2], f[3]
	}
	h := sha1.Sum([]byte(p.addr() + "|" + p.User))
	p.ID = hex.EncodeToString(h[:5])
	return p, nil
}

// browserServer — как подключить Chromium к прокси: адрес и логин/пароль для Playwright.
// Chromium не умеет SOCKS5 с паролем — для такого прокси поднимается локальный посредник
// (127.0.0.1, без пароля), который сам входит в прокси с логином и паролем.
func (ps *proxyStore) browserServer(p Proxy) (server, user, pass string, err error) {
	switch {
	case p.Proto != "socks5":
		return "http://" + p.addr(), p.User, p.Pass, nil
	case p.User == "":
		return "socks5://" + p.addr(), "", "", nil
	}
	addr, err := ps.relayFor(p.ID)
	if err != nil {
		return "", "", "", fmt.Errorf("посредник для SOCKS5: %w", err)
	}
	return "socks5://" + addr, "", "", nil
}

// relayFor — адрес локального посредника для SOCKS5-прокси с паролем (один на прокси, живёт до конца работы).
// Слушает только 127.0.0.1 — снаружи к нему не подключиться.
func (ps *proxyStore) relayFor(id string) (string, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if a, ok := ps.relays[id]; ok {
		return a, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	if ps.relays == nil {
		ps.relays = map[string]string{}
	}
	ps.relays[id] = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go ps.relayConn(c, id)
		}
	}()
	return ps.relays[id], nil
}

// relayConn — одно соединение браузера: SOCKS5 без пароля на входе, CONNECT через прокси с паролем на выходе.
func (ps *proxyStore) relayConn(c net.Conn, id string) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	fail := func(code byte) { c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}) }
	h := make([]byte, 2)
	if _, err := io.ReadFull(c, h); err != nil || h[0] != 5 {
		return
	}
	if _, err := io.ReadFull(c, make([]byte, h[1])); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return
	}
	if req[1] != 1 { // только CONNECT
		fail(7)
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		b := make([]byte, map[byte]int{1: 4, 4: 16}[req[3]])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	default:
		fail(8)
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return
	}
	p, ok := ps.get(id)
	if !ok {
		fail(1)
		return
	}
	up, err := socks5Dial(context.Background(), &p, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb)))), 20*time.Second)
	if err != nil {
		fail(5)
		return
	}
	defer up.Close()
	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, c); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done // одна сторона закрылась — закрываем обе (defer)
}

// Языки браузера для проверки локализации и часовой пояс по умолчанию для каждого.
var browserLocales = []struct{ Code, Name, TZ string }{
	{"ru-RU", "русский", "Europe/Moscow"},
	{"en-US", "английский (США)", "America/New_York"},
	{"en-GB", "английский (Британия)", "Europe/London"},
	{"tr-TR", "турецкий", "Europe/Istanbul"},
	{"uk-UA", "украинский", "Europe/Kyiv"},
	{"be-BY", "белорусский", "Europe/Minsk"},
	{"kk-KZ", "казахский", "Asia/Almaty"},
	{"uz-UZ", "узбекский", "Asia/Tashkent"},
	{"de-DE", "немецкий", "Europe/Berlin"},
	{"fr-FR", "французский", "Europe/Paris"},
	{"es-ES", "испанский", "Europe/Madrid"},
	{"it-IT", "итальянский", "Europe/Rome"},
	{"pt-BR", "португальский (Бразилия)", "America/Sao_Paulo"},
	{"pl-PL", "польский", "Europe/Warsaw"},
	{"ar-SA", "арабский", "Asia/Riyadh"},
	{"hi-IN", "хинди", "Asia/Kolkata"},
	{"ja-JP", "японский", "Asia/Tokyo"},
	{"zh-CN", "китайский", "Asia/Shanghai"},
}

// countryLocale — язык браузера «как у жителя страны» для режима «по стране прокси».
var countryLocale = map[string]string{
	"RU": "ru-RU", "BY": "ru-RU", "KZ": "kk-KZ", "UZ": "uz-UZ", "UA": "uk-UA", "TR": "tr-TR",
	"US": "en-US", "CA": "en-US", "GB": "en-GB", "IE": "en-GB", "AU": "en-GB", "DE": "de-DE", "AT": "de-DE", "CH": "de-DE",
	"FR": "fr-FR", "BE": "fr-FR", "ES": "es-ES", "MX": "es-ES", "AR": "es-ES", "IT": "it-IT", "PT": "pt-BR", "BR": "pt-BR",
	"PL": "pl-PL", "SA": "ar-SA", "AE": "ar-SA", "EG": "ar-SA", "IN": "hi-IN", "JP": "ja-JP", "CN": "zh-CN",
}

func localeTZ(code string) string {
	for _, l := range browserLocales {
		if l.Code == code {
			return l.TZ
		}
	}
	return ""
}

// --- API ---

func (s *server) handleProxies(w http.ResponseWriter, r *http.Request) {
	list, checking, last := s.proxies.all()
	sort.SliceStable(list, func(a, b int) bool { return list[a].OK && !list[b].OK })
	locales := make([]map[string]string, 0, len(browserLocales))
	for _, l := range browserLocales {
		locales = append(locales, map[string]string{"code": l.Code, "name": l.Name})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"proxies": list, "checking": checking, "lastRun": last, "everySec": int(proxyCheckEvery.Seconds()), "locales": locales,
	})
}

func (s *server) handleProxyAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "некорректный запрос: %v", err)
		return
	}
	added, bad := s.proxies.add(req.Text)
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "bad": bad})
}

func (s *server) handleProxyDelete(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]int{"removed": s.proxies.remove(r.PathValue("id"))})
}

func (s *server) handleProxyCheck(w http.ResponseWriter, r *http.Request) {
	s.proxies.kick()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
