// gametest — автотест браузерных игр: Playwright (Chromium) + зрение бота на чистом Go.
// Собирается и работает на Linux (сервер, виртуальные экраны комнат) и Windows (свой компьютер).
//
//	gametest -url https://example.com/game/ -scenario scenarios/smoke.json -out runs
//	gametest -serve 127.0.0.1:8090 -out runs     # веб-интерфейс
package main

import (
	"encoding/json"
	"flag"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/mxschmitt/playwright-go"
)

func main() {
	url := flag.String("url", "", "адрес WebGL-сборки")
	scenarioPath := flag.String("scenario", "", "свой JSON-сценарий вместо программы")
	programID := flag.String("program", "player", "программа бота: player, explorer, adcheck, watcher")
	outDir := flag.String("out", "runs", "папка для результатов")
	headless := flag.Bool("headless", false, "без окна (по умолчанию окно: на Linux — на DISPLAY, видно в noVNC; на Windows — за краем экрана)")
	width := flag.Int("w", 1280, "ширина окна")
	height := flag.Int("h", 720, "высота окна")
	loadTimeout := flag.Duration("load-timeout", 90*time.Second, "сколько ждать загрузки Unity")
	session := flag.Duration("session", time.Hour, "минимальная длительность игровой сессии (от загрузки игры)")
	repeat := flag.Bool("repeat", true, "повторять сценарий, пока не выйдет время сессии")
	brainDir := flag.String("brains", "brains", "папка, где бот хранит опыт по играм")
	warp := flag.Bool("warp", false, "браузер выходит в сеть через WARP")
	defaultWarp := "socks5://127.0.0.1:40000" // warp-cli в режиме proxy на Linux-сервере
	if runtime.GOOS != "linux" {
		defaultWarp = "" // на своём компьютере WARP-прокси обычно нет — галочку не показываем
	}
	warpProxy := flag.String("warp-proxy", defaultWarp, "адрес прокси WARP (пусто — WARP нет, галочка скрыта и игнорируется)")
	noAds := flag.Bool("no-ads", false, "блокировать рекламные сети")
	serveAddr := flag.String("serve", "", "запустить веб-интерфейс на этом адресе, например 127.0.0.1:8090")
	dataDir := flag.String("data", "data", "папка веб-интерфейса: комнаты, шаблоны игр, настройки")
	maxParallel := flag.Int("parallel", 2, "сколько комнат могут играть одновременно (по умолчанию; меняется в интерфейсе)")
	flag.Parse()

	if runtime.GOOS != "linux" && os.Getenv("PLAYWRIGHT_DRIVER_PATH") == "" {
		// На своём компьютере драйвер Playwright и Chromium ставятся сами при первом запуске (уже стоят — пропускается).
		// На Linux-сервере они ставятся заранее (см. README), у сервиса нет прав писать в /opt.
		log.Print("проверяю драйвер Playwright и Chromium (первый запуск скачивает ~150 МБ)…")
		if err := playwright.Install(&playwright.RunOptions{Browsers: []string{"chromium"}}); err != nil {
			log.Fatalf("установка Playwright: %v", err)
		}
	}

	base := Config{
		Headless:    *headless,
		Width:       *width,
		Height:      *height,
		LoadTimeout: *loadTimeout,
		Session:     *session,
		Repeat:      *repeat,
		BrainDir:    *brainDir,
	}

	if *serveAddr != "" {
		log.Fatal(serve(*serveAddr, *outDir, *dataDir, *warpProxy, *maxParallel, base))
	}

	if *url == "" {
		flag.Usage()
		os.Exit(2)
	}
	cfg := base
	cfg.URL = *url
	cfg.Program = programByID(*programID)
	cfg.Steps = cfg.Program.scenario()
	cfg.Repeat = false // программа сама занимает всю сессию
	cfg.NoAds = *noAds
	if *warp {
		cfg.Proxy = *warpProxy
	}
	if *scenarioPath != "" {
		data, err := os.ReadFile(*scenarioPath)
		if err != nil {
			log.Fatal(err)
		}
		cfg.Steps = nil
		if err := json.Unmarshal(data, &cfg.Steps); err != nil {
			log.Fatalf("сценарий %s: %v", *scenarioPath, err)
		}
		cfg.Repeat = *repeat
	}
	cfg.Dir = filepath.Join(*outDir, time.Now().Format("20060102-150405"))
	res := Run(cfg, log.Default(), nil)
	if res.Err != nil {
		log.Fatalf("ОШИБКА — %v (результаты: %s)", res.Err, cfg.Dir)
	}
	log.Printf("результаты: %s", cfg.Dir)
	if res.ConsoleErrors > 0 {
		os.Exit(1)
	}
}
