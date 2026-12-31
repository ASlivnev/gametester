package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// Config — параметры одного прогона.
type Config struct {
	URL         string
	Steps       []Step
	Dir         string // папка прогона: скриншоты и console.log
	Headless    bool
	Width       int
	Height      int
	LoadTimeout time.Duration
	Session     time.Duration // минимальная длительность игровой сессии, считая от загрузки игры
	Repeat      bool          // повторять сценарий, пока не выйдет время сессии
	BrainDir    string        // где бот хранит опыт по играм
	Program     Program       // как играет бот
	Proxy       string        // прокси браузера, например socks5://127.0.0.1:40000 (WARP); пусто — напрямую
	ProxyUser   string        // логин и пароль прокси из списка
	ProxyPass   string
	ListProxy   bool       // прокси из списка: в отчёт пишем язык, который увидела игра
	Locale      string     // язык браузера (navigator.language, Accept-Language): ru-RU, en-US…; пусто — как у сервера
	Timezone    string     // часовой пояс браузера: Europe/Moscow…; пусто — как у сервера
	NoAds       bool       // блокировать рекламные сети: реклама не грузится, игра получает failed
	Display     string     // X-экран для браузера (":101"); пусто — из окружения
	Live        *liveFrame // сюда пишется последний кадр игры (миниатюры комнат)
	TemplateID  string     // шаблон игры: опыт бота берётся из шаблона, а не по ссылке
	Setup       []Step     // подготовка: до ожидания игры (меню на HTML, выбор управления, «Начать»)
	Keys        []string   // клавиши игры (имена Playwright); пусто — стандартный набор бота
}

// normalizeKeys превращает «W A S D Space ArrowUp 1» в имена клавиш Playwright: KeyW … Space ArrowUp Digit1.
func normalizeKeys(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range strings.FieldsFunc(raw, func(r rune) bool { return r == ' ' || r == ',' || r == ';' || r == '\n' }) {
		switch {
		case len(k) == 1 && k[0] >= 'a' && k[0] <= 'z', len(k) == 1 && k[0] >= 'A' && k[0] <= 'Z':
			k = "Key" + strings.ToUpper(k)
		case len(k) == 1 && k[0] >= '0' && k[0] <= '9':
			k = "Digit" + k
		case strings.EqualFold(k, "space"), k == "пробел":
			k = "Space"
		case strings.EqualFold(k, "enter"):
			k = "Enter"
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// adHostsRe — рекламные сети и аукционы. Только нижний регистр и синтаксис, общий для Go и JS:
// регулярка уходит в драйвер Playwright.
var adHostsRe = regexp.MustCompile(`^https?://([^/]*\.)?(doubleclick\.net|googlesyndication\.com|googleadservices\.com|imasdk\.googleapis\.com|adservice\.google\.[a-z.]+|adtrafficquality\.google|amazon-adsystem\.com|adnxs\.com|criteo\.com|criteo\.net|rubiconproject\.com|pubmatic\.com|openx\.net|adform\.net|casalemedia\.com|360yield\.com|admatic\.de|adfox\.ru|an\.yandex\.ru|ssp\.playgama\.com)(/|:|$)|^https?://playgama\.com/common/ad\.js|^https?://yandex\.ru/ads/`)

// monitorInterval — как часто во время сессии снимать скриншот, FPS и память.
const monitorInterval = 5 * time.Minute

type Result struct {
	LoadTime      time.Duration
	ConsoleErrors int
	Stopped       bool
	Err           error
	AdsShown      int
	AdsClosed     int
	AdsStuck      int
	BotActions    int
	GameLang      string // язык, который увидела игра
}

// Step — один шаг сценария. Координаты x/y — доли от размера canvas (0..1).
type Step struct {
	Action    string  `json:"action"` // wait, click, move, drag, key, type, screenshot, clickImage, waitImage, clickText, waitText, showAd, autoplay
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	ToX       float64 `json:"toX,omitempty"`
	ToY       float64 `json:"toY,omitempty"`
	Key       string  `json:"key,omitempty"`  // имя клавиши Playwright: Space, ArrowLeft, KeyW...
	Text      string  `json:"text,omitempty"` // для type; для clickText/waitText — текст на экране
	HoldMs    int     `json:"holdMs,omitempty"`
	Ms        int     `json:"ms,omitempty"`        // для wait; для autoplay — сколько играть (0 — до конца сессии)
	Name      string  `json:"name,omitempty"`      // имя скриншота
	Template  string  `json:"template,omitempty"`  // картинка-образец для clickImage/waitImage
	Threshold float64 `json:"threshold,omitempty"` // порог совпадения, по умолчанию 0.8
	TimeoutMs int     `json:"timeoutMs,omitempty"`
	Optional  bool    `json:"optional,omitempty"` // не получилось — не провал, идём дальше
}

func (s Step) String() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Run выполняет прогон. Закрытие stop прерывает его.
func Run(cfg Config, lg *log.Logger, stop <-chan struct{}) (res Result) {
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		res.Err = err
		return
	}
	pw, err := playwright.Run()
	if err != nil {
		res.Err = fmt.Errorf("playwright: %w", err)
		return
	}
	defer pw.Stop()

	var proxy *playwright.Proxy
	if cfg.Proxy != "" {
		proxy = &playwright.Proxy{Server: cfg.Proxy}
		if cfg.ProxyUser != "" {
			proxy.Username, proxy.Password = playwright.String(cfg.ProxyUser), playwright.String(cfg.ProxyPass)
		}
		lg.Printf("браузер выходит в сеть через прокси %s", cfg.Proxy)
	}
	var args []string
	if cfg.Locale != "" {
		args = append(args, "--lang="+cfg.Locale) // язык интерфейса Chromium — как у жителя страны
	}
	if virtualDisplay {
		// На VDS нет GPU — WebGL рендерится программно через SwiftShader. Окно — на экране комнаты (Xvfb).
		args = append(args, "--use-angle=swiftshader", "--enable-unsafe-swiftshader", "--window-position=0,0")
	} else {
		// Свой компьютер (Windows): настоящая видеокарта, окно спрятано за краем экрана — смотрим через панель.
		// Без отключения подсчёта перекрытия Windows считает такое окно невидимым и замораживает отрисовку.
		// Звук выключен: игры в комнатах не должны шуметь на компьютере (на сервере звуковой карты и так нет).
		args = append(args, "--window-position=-32000,-32000", "--disable-features=CalculateNativeWinOcclusion", "--mute-audio")
	}
	var env map[string]string
	if cfg.Display != "" { // свой экран комнаты; env у Playwright заменяет окружение целиком — копируем
		env = map[string]string{}
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		env["DISPLAY"] = cfg.Display
	}
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
		Headless: playwright.Bool(cfg.Headless),
		Proxy:    proxy,
		Env:      env,
		Args: append(args,
			"--ignore-gpu-blocklist",
			"--autoplay-policy=no-user-gesture-required",
			// Чтобы за час сессии вкладку не притормозили как фоновую.
			"--disable-background-timer-throttling",
			"--disable-renderer-backgrounding",
			"--disable-backgrounding-occluded-windows",
			fmt.Sprintf("--window-size=%d,%d", cfg.Width, cfg.Height+100),
		),
	})
	if err != nil {
		res.Err = fmt.Errorf("запуск Chromium: %w", err)
		return
	}
	defer browser.Close()

	var stopped atomic.Bool
	done := make(chan struct{})
	defer close(done)
	// Страховка от зависшего шага: сессия + загрузка + запас.
	maxDuration := cfg.Session + cfg.LoadTimeout + 15*time.Minute
	go func() {
		timer := time.NewTimer(maxDuration)
		defer timer.Stop()
		select {
		case <-stop:
			lg.Print("остановлено пользователем")
		case <-timer.C:
			lg.Printf("превышено максимальное время прогона %s", maxDuration)
		case <-done:
			return
		}
		stopped.Store(true)
		browser.Close()
	}()

	pageOpts := playwright.BrowserNewPageOptions{
		Viewport: &playwright.Size{Width: cfg.Width, Height: cfg.Height},
	}
	if cfg.Locale != "" {
		pageOpts.Locale = playwright.String(cfg.Locale)
	}
	if cfg.Timezone != "" {
		pageOpts.TimezoneId = playwright.String(cfg.Timezone)
	}
	page, err := browser.NewPage(pageOpts)
	if err != nil {
		res.Err = err
		return
	}

	logFile, err := os.Create(filepath.Join(cfg.Dir, "console.log"))
	if err != nil {
		res.Err = err
		return
	}
	defer logFile.Close()
	// Ошибки считаются только с домена игры: на порталах консоль забита ошибками рекламных сетей.
	errs := &consoleErrors{}
	page.On("console", func(msg playwright.ConsoleMessage) {
		src := ""
		if loc := msg.Location(); loc != nil {
			src = loc.URL
		}
		fmt.Fprintf(logFile, "[%s] %s", msg.Type(), msg.Text())
		if src != "" {
			fmt.Fprintf(logFile, "  (%s)", src)
		}
		fmt.Fprintln(logFile)
		if msg.Type() == "error" {
			errs.add(src)
		}
	})
	page.On("pageerror", func(err error) {
		fmt.Fprintf(logFile, "[pageerror] %v\n", err)
		// Источник — первый адрес в тексте или стеке ошибки (рекламные фреймы тоже кидают pageerror).
		text := err.Error()
		var pe *playwright.Error
		if errors.As(err, &pe) {
			text += "\n" + pe.Stack
		}
		errs.add(urlRe.FindString(text))
	})
	errorCount := errs // для монитора и итогов
	var crashed atomic.Bool
	page.OnCrash(func(playwright.Page) {
		lg.Print("вкладка с игрой упала (crash)")
		crashed.Store(true)
	})

	bp := brainPath(cfg.BrainDir, cfg.URL, cfg.Program.ID)
	if cfg.TemplateID != "" {
		bp = templateBrainPath(cfg.BrainDir, cfg.TemplateID, cfg.Program.ID)
	}
	r := &runner{page: page, dir: cfg.Dir, lg: lg, url: cfg.URL, brainPath: bp, viewW: cfg.Width, viewH: cfg.Height, prog: cfg.Program, live: cfg.Live}
	langCheck := cfg.Locale != "" || cfg.ListProxy
	initScript := noScrollKeysScript + "\n" + gameReadyHookScript + "\n" + yandexAdScript + "\n" + yandexAdStateScript
	if langCheck {
		initScript += "\n" + yandexLangScript
	}
	if err := page.AddInitScript(playwright.Script{Content: playwright.String(initScript)}); err != nil {
		lg.Printf("не удалось подключить служебные скрипты: %v", err)
	}
	var adsBlocked atomic.Int32
	if cfg.NoAds {
		if err := page.Context().Route(adHostsRe, func(rt playwright.Route) {
			adsBlocked.Add(1)
			rt.Abort("blockedbyclient")
		}); err != nil {
			res.Err = fmt.Errorf("не удалось включить блокировку рекламы: %w", err)
			return
		}
		lg.Print("режим «без рекламы»: запросы к рекламным сетям блокируются")
		defer func() {
			lg.Printf("заблокировано рекламных запросов: %d", adsBlocked.Load())
		}()
	}
	if err := r.startScreencast(cfg.Width, cfg.Height); err != nil {
		lg.Printf("трансляция экрана недоступна, буду делать обычные скриншоты: %v", err)
	}
	r.alive = func() bool { return !stopped.Load() && !crashed.Load() }
	r.ads = &adGuard{r: r}
	defer func() {
		res.ConsoleErrors = int(errorCount.Load())
		res.Stopped = stopped.Load()
		r.ads.mu.Lock()
		res.AdsShown, res.AdsClosed, res.AdsStuck = r.ads.Shown, r.ads.Closed, r.ads.Stuck
		r.ads.mu.Unlock()
		res.BotActions = r.botActions
		lg.Printf("реклама: %s", r.ads.stats())
		if res.Err != nil && !res.Stopped {
			r.screenshot("FAIL")
		}
	}()

	start := time.Now()
	lg.Printf("открываю %s", cfg.URL)
	// Ждём только HTML (domcontentloaded), а не «load»: порталы и медленные прокси догружают картинки и рекламу
	// минутами, и «load» может не наступить вовсе. Готова ли игра — решает ожидание canvas дальше.
	if _, err := page.Goto(cfg.URL, playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateDomcontentloaded,
		Timeout:   playwright.Float(float64(cfg.LoadTimeout.Milliseconds())),
	}); err != nil {
		// Тайм-аут, но страница уже открылась (адрес сменился) — не провал: продолжаем ждать игру.
		// Сетевые ошибки (прокси не отвечает, сайт недоступен) — провал сразу.
		if u := page.URL(); !errors.Is(err, playwright.ErrTimeout) || u == "" || u == "about:blank" {
			res.Err = fmt.Errorf("открытие страницы: %w", err)
			return
		}
		lg.Printf("страница не догрузилась за %s — продолжаю, жду игру", cfg.LoadTimeout)
	}
	go r.ads.loop(done) // cookies и реклама могут появиться ещё до загрузки игры
	r.keys = cfg.Keys
	// Подготовка: меню на HTML до появления canvas (выбор управления, «Начать игру»).
	for i, s := range cfg.Setup {
		if !r.alive() {
			return
		}
		lg.Printf("подготовка %d: %s", i+1, s)
		if err := r.do(s); err != nil {
			if s.Optional {
				lg.Printf("  необязательный шаг не вышел: %v", err)
				continue
			}
			res.Err = fmt.Errorf("подготовка, шаг %d (%s): %w", i+1, s.Action, err)
			return
		}
	}
	if err := r.waitForUnity(cfg.LoadTimeout); err != nil {
		res.Err = fmt.Errorf("загрузка: %w", err)
		return
	}
	res.LoadTime = time.Since(start)
	lg.Printf("игра загружена за %s", res.LoadTime.Round(time.Millisecond))
	if langCheck {
		res.GameLang = r.reportLang()
	}
	if f := r.gameFrame(); f != nil {
		errs.setGameHost(hostOf(f.URL()))
	}

	sessionStart := time.Now()
	sessionEnd := sessionStart.Add(cfg.Session)
	r.sessionEnd = sessionEnd
	elapsed := func() string { return fmtDuration(time.Since(sessionStart)) }
	lg.Printf("игровая сессия: %s, повтор сценария: %v", fmtDuration(cfg.Session), cfg.Repeat)

	go func() {
		ticker := time.NewTicker(monitorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				r.monitor(elapsed(), int(errorCount.Load()))
			}
		}
	}()

	// checkAlive — false, если сессию пора прервать (стоп или падение вкладки).
	checkAlive := func() bool {
		if crashed.Load() && res.Err == nil {
			res.Err = fmt.Errorf("вкладка с игрой упала на %s сессии", elapsed())
		}
		return !stopped.Load() && res.Err == nil
	}

	for iter := 1; ; iter++ {
		if iter > 1 {
			lg.Printf("повтор сценария №%d (%s)", iter, elapsed())
		}
		iterStart := time.Now()
		for i, s := range cfg.Steps {
			if !checkAlive() {
				return
			}
			if iter > 1 {
				if time.Now().After(sessionEnd) {
					break
				}
				if s.Action == "screenshot" { // на повторах скриншоты делает монитор
					continue
				}
			} else {
				lg.Printf("шаг %d: %s", i+1, s)
			}
			if err := r.do(s); err != nil {
				if s.Optional {
					lg.Printf("  необязательный шаг не вышел: %v", err)
					continue
				}
				res.Err = fmt.Errorf("шаг %d (%s) на %s сессии: %w", i+1, s.Action, elapsed(), err)
				return
			}
		}
		if !cfg.Repeat || len(cfg.Steps) == 0 || time.Now().After(sessionEnd) {
			break
		}
		if time.Since(iterStart) < time.Second { // сценарий без пауз не должен крутиться вхолостую
			page.WaitForTimeout(1000)
		}
	}

	if remaining := time.Until(sessionEnd); remaining > 0 {
		lg.Printf("сценарий выполнен, держу игру открытой до конца сессии (ещё %s)", fmtDuration(remaining))
	}
	for time.Now().Before(sessionEnd) {
		if !checkAlive() {
			return
		}
		page.WaitForTimeout(float64(min(time.Until(sessionEnd), 5*time.Second).Milliseconds()))
	}
	if !checkAlive() {
		return
	}
	if time.Since(time.Unix(0, r.lastMonitor.Load())) > 30*time.Second { // если периодический замер только что был — не дублируем
		r.monitor(elapsed(), int(errorCount.Load()))
	}
	r.screenshot("session-end")
	lg.Printf("сессия завершена (%s), ошибок в консоли: %d", elapsed(), errorCount.Load())
	return
}

// consoleErrors копит источники ошибок консоли, а считает только относящиеся к игре.
type consoleErrors struct {
	mu       sync.Mutex
	hosts    []string // хост скрипта/ресурса, "" — неизвестен (считается ошибкой игры)
	gameHost string
}

var urlRe = regexp.MustCompile(`https?://[^\s"')]+`)

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func (c *consoleErrors) add(src string) {
	c.mu.Lock()
	c.hosts = append(c.hosts, hostOf(src))
	c.mu.Unlock()
}

func (c *consoleErrors) setGameHost(h string) {
	c.mu.Lock()
	c.gameHost = h
	c.mu.Unlock()
}

// Load — число ошибок игры (пока игра не найдена — все ошибки).
func (c *consoleErrors) Load() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, h := range c.hosts {
		if h == "" || c.gameHost == "" || h == c.gameHost {
			n++
		}
	}
	return n
}

// monitor пишет в лог FPS и память JS и делает скриншот — чтобы видеть зависания и утечки за долгую сессию.
func (r *runner) monitor(at string, consoleErrors int) {
	r.lastMonitor.Store(time.Now().UnixNano())
	v, err := r.page.Evaluate(`() => new Promise(resolve => {
		let frames = 0;
		const t0 = performance.now();
		const tick = () => {
			frames++;
			if (performance.now() - t0 < 1000) requestAnimationFrame(tick);
			else resolve({
				fps: Math.round(frames * 1000 / (performance.now() - t0)),
				heapMb: performance.memory ? Math.round(performance.memory.usedJSHeapSize / 1048576) : -1,
			});
		};
		requestAnimationFrame(tick);
	})`)
	if err != nil {
		r.lg.Printf("[монитор %s] не удалось снять метрики: %v", at, err)
		return
	}
	m, _ := v.(map[string]any)
	r.lg.Printf("[монитор %s] FPS %v, память JS %v МБ, ошибок в консоли %d", at, m["fps"], m["heapMb"], consoleErrors)
	r.screenshot("monitor-" + strings.ReplaceAll(at, ":", "-"))
}

func fmtDuration(d time.Duration) string {
	d = d.Round(time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
}

type runner struct {
	page playwright.Page
	dir  string
	lg   *log.Logger
	shot atomic.Int32 // скриншоты делают и сценарий, и монитор

	url        string
	brainPath  string
	sessionEnd time.Time
	alive      func() bool // false — прогон остановлен или вкладка упала
	ads        *adGuard
	input      sync.Mutex // мышь и клавиатуру использует кто-то один: сценарий, бот или страж рекламы
	botActions int

	frameMu sync.Mutex
	game    playwright.Frame // фрейм с canvas игры (на порталах игра внутри iframe)

	cast         *screencast
	viewW, viewH int
	prog         Program
	lastMonitor  atomic.Int64 // время последнего замера монитора, UnixNano
	live         *liveFrame   // кадры для миниатюры комнаты (может быть nil)
	keys         []string     // клавиши игры из шаблона
	dangerLogged map[string]bool
}

const canvasSelector = "#unity-canvas, canvas"

// gameFrame находит фрейм с самым большим canvas — это игра. Результат кэшируется.
func (r *runner) gameFrame() playwright.Frame {
	r.frameMu.Lock()
	defer r.frameMu.Unlock()
	if r.game != nil && !r.game.IsDetached() {
		return r.game
	}
	r.game = nil
	bestArea := 10000.0 // мелкие canvas (капчи, счётчики) не считаем
	for _, f := range r.page.Frames() {
		if f.IsDetached() || strings.HasPrefix(f.Name(), "google_ads_iframe") {
			continue
		}
		loc := f.Locator(canvasSelector).First()
		if n, err := loc.Count(); err != nil || n == 0 {
			continue
		}
		box, err := loc.BoundingBox(playwright.LocatorBoundingBoxOptions{Timeout: playwright.Float(500)})
		if err != nil || box == nil {
			continue
		}
		if area := box.Width * box.Height; area > bestArea {
			r.game, bestArea = f, area
		}
	}
	return r.game
}

func (r *runner) canvasBox() (*playwright.Rect, error) {
	f := r.gameFrame()
	if f == nil {
		return nil, fmt.Errorf("canvas игры не найден")
	}
	box, err := f.Locator(canvasSelector).First().BoundingBox(playwright.LocatorBoundingBoxOptions{Timeout: playwright.Float(3000)})
	if err != nil {
		return nil, err
	}
	if box == nil {
		return nil, fmt.Errorf("canvas не виден")
	}
	return box, nil
}

// pointClear — в точке (x, y) страницы действительно игра, а не реклама или окно поверх неё.
// Защищает от случайного клика по рекламе.
func (r *runner) pointClear(x, y float64) bool {
	f := r.gameFrame()
	if f == nil {
		return false
	}
	pt := []float64{x, y}
	if f == r.page.MainFrame() {
		v, err := f.Evaluate(`([x, y]) => {
			const el = document.elementFromPoint(x, y);
			const c = document.querySelector('`+canvasSelector+`');
			return !!el && !!c && (el === c || (c.parentElement && c.parentElement.contains(el)));
		}`, pt)
		return err == nil && v == true && r.notDangerous(f, x, y)
	}
	el, err := f.FrameElement()
	if err != nil {
		return false
	}
	defer el.Dispose()
	v, err := el.Evaluate(`(frame, [x, y]) => document.elementFromPoint(x, y) === frame`, pt)
	if err != nil || v != true {
		return false
	}
	box, err := el.BoundingBox() // координаты внутри фрейма игры
	if err != nil || box == nil {
		return false
	}
	return r.notDangerous(f, x-box.X, y-box.Y)
}

// dangerJS — элемент под курсором (или его родитель) — кнопка необратимого действия.
const dangerJS = `([x, y]) => {
	for (let e = document.elementFromPoint(x, y), i = 0; e && i < 5; e = e.parentElement, i++) {
		const t = ((e.innerText || '') + ' ' + (e.getAttribute && e.getAttribute('aria-label') || '')).trim();
		// только сама кнопка (короткий текст), а не весь диалог, где она лежит рядом с «Продолжить»
		if (t.length < 30 && /сброс|сбросить|reset|удалить|delete|стереть|erase|wipe|начать заново/i.test(t)) return t.replace(/\s+/g, ' ');
	}
	return '';
}`

// notDangerous — в точке (в координатах фрейма f) нет кнопок сброса прогресса, удаления и т.п.
// Защищает и от случайных кликов бота по HTML-меню поверх игры («Пауза → Сбросить прогресс»).
func (r *runner) notDangerous(f playwright.Frame, x, y float64) bool {
	v, err := f.Evaluate(dangerJS, []float64{x, y})
	if err != nil {
		return true // не смогли проверить — canvas без HTML-оверлея, как обычно
	}
	if t, _ := v.(string); t != "" {
		if r.dangerLogged == nil {
			r.dangerLogged = map[string]bool{}
		}
		if !r.dangerLogged[t] {
			r.dangerLogged[t] = true
			r.lg.Printf("[бот] не нажимаю: под курсором «%s»", t)
		}
		return false
	}
	return true
}

// waitForUnity ждёт появления canvas (в любом фрейме) и исчезновения лоадера стандартного Unity-шаблона.
func (r *runner) waitForUnity(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var f playwright.Frame
	for i := 0; ; i++ {
		if f = r.gameFrame(); f != nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("canvas игры не появился за %s", timeout)
		}
		if i%5 == 4 { // игра может ждать HTML-кнопку старта («Начать игру») — жмём её
			r.tryContinue(func(string) bool { return false })
		}
		r.page.WaitForTimeout(1000)
	}
	if f != r.page.MainFrame() {
		r.lg.Printf("игра во фрейме %s", shortFrame(f))
	}
	if _, err := f.WaitForFunction(`() => {
		const bar = document.querySelector('#unity-loading-bar, #loadingBlock, .loading');
		return !bar || getComputedStyle(bar).display === 'none' || bar.offsetParent === null;
	}`, nil, playwright.FrameWaitForFunctionOptions{
		Timeout: playwright.Float(float64(time.Until(deadline).Milliseconds())),
	}); err != nil {
		return err
	}

	// Игры на Playgama Bridge сами сообщают о готовности — ждём этого сигнала.
	if _, err := f.WaitForFunction(`() => !!(window.bridge && window.bridge.platform)`, nil, playwright.FrameWaitForFunctionOptions{
		Timeout: playwright.Float(15000),
	}); err != nil {
		return nil // Bridge нет — хватает canvas и полосы загрузки
	}
	if _, err := r.page.MainFrame().WaitForFunction(`() => !!window.__gtGameReady`, nil, playwright.FrameWaitForFunctionOptions{
		Timeout: playwright.Float(math.Max(1000, float64(time.Until(deadline).Milliseconds()))),
	}); err != nil {
		r.lg.Printf("⚠ игра не отправила game_ready в Playgama Bridge за %s — продолжаю без него", timeout)
		return nil
	}
	r.lg.Print("игра сообщила Playgama Bridge: game_ready")
	return nil
}

func (r *runner) canvasPoint(fx, fy float64) (float64, float64, error) {
	box, err := r.canvasBox()
	if err != nil {
		return 0, 0, err
	}
	return box.X + box.Width*fx, box.Y + box.Height*fy, nil
}

func (r *runner) do(s Step) error {
	mouse, kb := r.page.Mouse(), r.page.Keyboard()
	switch s.Action {
	case "wait":
		r.page.WaitForTimeout(float64(s.Ms))
	case "click", "move":
		x, y, err := r.canvasPoint(s.X, s.Y)
		if err != nil {
			return err
		}
		if s.Action == "move" {
			return mouse.Move(x, y, playwright.MouseMoveOptions{Steps: playwright.Int(10)})
		}
		return r.click(x, y)
	case "drag":
		x1, y1, err := r.canvasPoint(s.X, s.Y)
		if err != nil {
			return err
		}
		x2, y2, _ := r.canvasPoint(s.ToX, s.ToY)
		if err := mouse.Move(x1, y1); err != nil {
			return err
		}
		mouse.Down()
		mouse.Move(x2, y2, playwright.MouseMoveOptions{Steps: playwright.Int(20)})
		return mouse.Up()
	case "key":
		if s.HoldMs > 0 {
			if err := kb.Down(s.Key); err != nil {
				return err
			}
			r.page.WaitForTimeout(float64(s.HoldMs))
			return kb.Up(s.Key)
		}
		return kb.Press(s.Key)
	case "type":
		return kb.Type(s.Text, playwright.KeyboardTypeOptions{Delay: playwright.Float(50)})
	case "screenshot":
		_, err := r.screenshot(s.Name)
		return err
	case "clickImage", "waitImage":
		x, y, err := r.waitImage(s)
		if err != nil {
			return err
		}
		if s.Action == "clickImage" {
			return r.click(x, y)
		}
	case "showAd": // вызвать рекламу через Playgama Bridge: key "rewarded" или по умолчанию interstitial
		return r.showAd(s.Key)
	case "clickText", "waitText":
		return r.clickText(s)
	case "autoplay":
		until := r.sessionEnd
		if s.Ms > 0 {
			until = time.Now().Add(time.Duration(s.Ms) * time.Millisecond)
		}
		return r.autoplay(until)
	default:
		return fmt.Errorf("неизвестное действие %q", s.Action)
	}
	return nil
}

// clickText ищет видимый текст на странице и во всех фреймах (кроме рекламы) и нажимает на него —
// для меню на HTML: «WASD + UIO / JKL», «Начать игру». waitText только ждёт появления.
// Пока на экране реклама — ждёт, пока её закроют.
func (r *runner) clickText(s Step) error {
	timeout := time.Duration(s.TimeoutMs) * time.Millisecond
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	// Без учёта регистра и пробелов: в HTML часто «Начать игру», а заглавными его делает CSS.
	words := strings.Fields(s.Text)
	for i, w := range words {
		words[i] = strings.ReplaceAll(regexp.QuoteMeta(w), "/", `\/`)
	}
	sel := fmt.Sprintf(`text=/^\s*%s\s*$/i >> visible=true`, strings.Join(words, `\s+`))
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !r.alive() {
			return fmt.Errorf("остановлено")
		}
		if r.ads.active() {
			r.ads.waitClear(adStuckAfter + 30*time.Second)
			continue
		}
		for _, f := range r.page.Frames() {
			if f.IsDetached() || strings.HasPrefix(f.Name(), "google_ads_iframe") {
				continue
			}
			loc := f.Locator(sel).First()
			if n, err := loc.Count(); err != nil || n == 0 {
				continue
			}
			if s.Action == "waitText" {
				r.lg.Printf("  текст «%s» на экране", s.Text)
				return nil
			}
			r.input.Lock()
			err := loc.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(3000)})
			r.input.Unlock()
			if err == nil {
				r.lg.Printf("  нажал «%s»", s.Text)
				return nil
			}
		}
		r.page.WaitForTimeout(1000)
	}
	return fmt.Errorf("текст «%s» не найден за %s", s.Text, timeout)
}

// continueRe — HTML-кнопки, которыми игра продолжается после проигрыша/паузы/меню.
// Нажимаются, когда бот застрял (программа «Клавиатура» иначе мышью не кликает).
const continueRe = `/^\s*(продолжить|играть снова|играть ещё|играть еще|ещё раз|еще раз|начать игру|в бой|continue|play again|restart|retry|try again|start|ok)\s*$/i`

// tryContinue нажимает первую видимую кнопку «продолжить» в игре. Возвращает её текст или "".
func (r *runner) tryContinue(skip func(text string) bool) string {
	if r.ads.active() {
		return ""
	}
	for _, f := range r.page.Frames() {
		if f.IsDetached() || strings.HasPrefix(f.Name(), "google_ads_iframe") || f == r.page.MainFrame() {
			continue // на странице портала свои «Продолжить» (подписки, логин) — не трогаем
		}
		loc := f.Locator("text=" + continueRe + " >> visible=true").First()
		if n, err := loc.Count(); err != nil || n == 0 {
			continue
		}
		text, _ := loc.InnerText(playwright.LocatorInnerTextOptions{Timeout: playwright.Float(1000)})
		text = strings.TrimSpace(text)
		if skip(text) {
			continue
		}
		r.input.Lock()
		err := loc.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(2000)})
		r.input.Unlock()
		if err == nil {
			r.lg.Printf("[бот] нажал «%s»", text)
			return text
		}
	}
	return ""
}

// showAd вызывает рекламу через Playgama Bridge: kind "rewarded" или interstitial.
func (r *runner) showAd(kind string) error {
	f := r.gameFrame()
	if f == nil {
		return fmt.Errorf("игра не найдена")
	}
	v, err := f.Evaluate(`(kind) => {
		const ad = window.bridge && window.bridge.advertisement;
		if (!ad) return 'в игре нет Playgama Bridge';
		if (kind === 'rewarded') ad.showRewarded(); else ad.showInterstitial();
		return '';
	}`, kind)
	if err != nil {
		return err
	}
	if msg, _ := v.(string); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// click кликает с небольшой паузой между down/up — Unity иногда пропускает мгновенные клики.
// Если поверх игры реклама — сначала ждёт, пока её закроют; по перекрытой точке не кликает.
func (r *runner) click(x, y float64) error {
	r.ads.waitClear(adStuckAfter + 30*time.Second)
	r.input.Lock()
	defer r.input.Unlock()
	if !r.pointClear(x, y) {
		r.lg.Printf("  клик (%.0f, %.0f) пропущен: точка перекрыта", x, y)
		return nil
	}
	mouse := r.page.Mouse()
	if err := mouse.Move(x, y); err != nil {
		return err
	}
	mouse.Down()
	r.page.WaitForTimeout(80)
	return mouse.Up()
}

// waitImage ищет образец на экране (OpenCV template matching), пока не найдёт или не выйдет таймаут.
func (r *runner) waitImage(s Step) (float64, float64, error) {
	threshold := s.Threshold
	if threshold == 0 {
		threshold = 0.8
	}
	timeout := time.Duration(s.TimeoutMs) * time.Millisecond
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	best := 0.0
	for time.Now().Before(deadline) {
		var img []byte
		if r.cast != nil {
			img = r.cast.latest()
		}
		if img == nil {
			var err error
			if img, err = r.page.Screenshot(); err != nil {
				return 0, 0, err
			}
		}
		m, err := findTemplate(img, s.Template)
		if err != nil {
			return 0, 0, err
		}
		if m.Score >= threshold {
			r.lg.Printf("  найдено %s в (%.0f, %.0f), совпадение %.2f", s.Template, m.X, m.Y, m.Score)
			return m.X, m.Y, nil
		}
		best = max(best, m.Score)
		r.page.WaitForTimeout(500)
	}
	r.screenshot("not-found-" + strings.TrimSuffix(filepath.Base(s.Template), filepath.Ext(s.Template)))
	return 0, 0, fmt.Errorf("%s не найден за %s (лучшее совпадение %.2f < %.2f)", s.Template, timeout, best, threshold)
}

func (r *runner) screenshot(name string) (string, error) {
	n := r.shot.Add(1)
	if name == "" {
		name = "shot"
	}
	// Обычно — кадр из трансляции (без мигания окна); если её нет — настоящий скриншот.
	path := filepath.Join(r.dir, fmt.Sprintf("%02d-%s.jpg", n, name))
	var err error
	if !r.saveFrame(path) {
		path = strings.TrimSuffix(path, ".jpg") + ".png"
		_, err = r.page.Screenshot(playwright.PageScreenshotOptions{Path: playwright.String(path)})
	}
	if err == nil {
		r.lg.Printf("  скриншот %s", filepath.Base(path))
	}
	return path, err
}
