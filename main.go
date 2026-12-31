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
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// installPlaywright ставит драйвер Playwright и Chromium (на своём компьютере). Недокачанный драйвер
// (папка есть, а node или cli.js нет — например, оборвалась загрузка) playwright-go сам не чинит:
// такие папки удаляем перед установкой. При сетевой ошибке — ещё две попытки.
func installPlaywright() error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		removeBrokenDrivers()
		if err = playwright.Install(&playwright.RunOptions{Browsers: []string{"chromium"}}); err == nil {
			return nil
		}
		log.Printf("попытка %d не удалась: %v", attempt, err)
		time.Sleep(3 * time.Second)
	}
	removeBrokenDrivers()
	return err
}

// playwrightDriverVersion — версия драйвера, которую ставит playwright-go из go.mod (v0.6401.0 → 1.64.1).
// Чиним только её: рядом могут лежать драйверы других версий от других проектов.
const playwrightDriverVersion = "1.64.1"

func removeBrokenDrivers() {
	cache, err := os.UserCacheDir()
	if err != nil {
		return
	}
	dir := filepath.Join(cache, "ms-playwright-go", playwrightDriverVersion)
	if _, err := os.Stat(dir); err != nil {
		return // ещё не ставился
	}
	node := filepath.Join(dir, "node")
	if runtime.GOOS == "windows" {
		node += ".exe"
	}
	_, errNode := os.Stat(node)
	_, errCLI := os.Stat(filepath.Join(dir, "package", "cli.js"))
	if errNode != nil || errCLI != nil {
		log.Printf("удаляю недокачанный драйвер Playwright: %s", dir)
		os.RemoveAll(dir)
	}
}

// openBrowser открывает ссылку в браузере по умолчанию (Windows, macOS).
func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		return
	}
	if err := cmd.Start(); err != nil {
		log.Printf("не удалось открыть браузер: %v — откройте %s вручную", err, u)
	}
}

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
	// WARP в режиме proxy (warp-cli mode proxy, port 40000) — на Linux-сервере и на Windows одинаково.
	// Галочка в панели видна, только пока прокси реально слушает порт.
	warpProxy := flag.String("warp-proxy", "socks5://127.0.0.1:40000", "адрес прокси WARP (пусто — WARP выключен совсем)")
	noAds := flag.Bool("no-ads", false, "блокировать рекламные сети")
	serveAddr := flag.String("serve", "", "запустить веб-интерфейс на этом адресе: 127.0.0.1:8090 — только этот компьютер, 0.0.0.0:8090 — вся локальная сеть")
	authSpec := flag.String("auth", "", "логин:пароль панели (если панель видна в сети); по умолчанию — admin и случайный пароль из data/auth.json")
	dataDir := flag.String("data", "data", "папка веб-интерфейса: комнаты, шаблоны игр, настройки")
	maxParallel := flag.Int("parallel", 2, "сколько комнат могут играть одновременно (по умолчанию; меняется в интерфейсе)")
	flag.Parse()

	if runtime.GOOS != "linux" && os.Getenv("PLAYWRIGHT_DRIVER_PATH") == "" {
		// На своём компьютере драйвер Playwright и Chromium ставятся сами при первом запуске (уже стоят — пропускается).
		// На Linux-сервере они ставятся заранее (см. README), у сервиса нет прав писать в /opt.
		log.Print("проверяю драйвер Playwright и Chromium (первый запуск скачивает ~150 МБ)…")
		if err := installPlaywright(); err != nil {
			log.Fatalf("установка Playwright: %v\n\nНужен доступ к nodejs.org, registry.npmjs.org и cdn.playwright.dev"+
				" (проверьте интернет, VPN, антивирус). Повторный запуск продолжит с начала — недокачанное удаляется само.", err)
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

	if *serveAddr == "" && *url == "" {
		if runtime.GOOS == "linux" { // на сервере запуск всегда с явными флагами (systemd)
			flag.Usage()
			os.Exit(2)
		}
		// Свой компьютер: запуск без параметров (двойной клик, go run ./) — панель видна в локальной сети
		// (с паролем, см. auth.go), на самом компьютере открывается в браузере без пароля.
		*serveAddr = "0.0.0.0:8090"
		if os.Getenv("GT_RESTARTED") == "" { // после перезапуска кнопкой панель уже открыта
			go func() {
				time.Sleep(2 * time.Second)
				openBrowser("http://localhost:8090/")
			}()
		}
	}
	if *serveAddr != "" {
		log.Fatal(serve(*serveAddr, *outDir, *dataDir, *warpProxy, *authSpec, *maxParallel, base))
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
