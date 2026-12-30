package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// Кнопки закрытия рекламы. Ищутся только среди видимых элементов, в рекламных фреймах
// и на самой странице (не в игре). По самой рекламе бот никогда не кликает.
//
// Только «честные» кнопки, которые появляются, когда рекламу уже можно закрыть без потерь.
// У Google rewarded есть ещё досрочная кнопка «Close» (#close-button): она открывает
// «Close Ad? You will lose your reward» и ставит рекламу на паузу — её нажимать нельзя,
// поэтому селекторов вида «любой элемент с текстом Close» здесь нет.
var adCloseSelectors = []string{
	`[aria-label="Close ad"]`, // Google GPT: interstitial после отсчёта, rewarded после выдачи награды
	`[role="button"][aria-label="Close"]`,
	`button[aria-label="Close ad" i]`,
	`[aria-label="Закрыть рекламу" i]`,
	`button.videoAdUiSkipButton`, // IMA: «Пропустить», появляется, когда видео уже можно пропустить
}

// adClickPause — после нажатия даём рекламе время закрыться, прежде чем жать снова.
const adClickPause = 4 * time.Second

// Кнопки согласия на cookies (Google Funding Choices и типовые CMP).
var consentSelectors = []string{
	`button.fc-cta-consent`,
	`#onetrust-accept-btn-handler`,
	`role=button[name=/^(Consent|Accept all|Accept|I agree|Agree|Allow all|Согласен|Принять|Принять все|Разрешить все)$/i]`,
}

// Закрытие рекламных окон самого портала (промо Яндекс Игр и т.п.) — только на верхней странице и только
// когда SDK портала сообщил, что реклама открыта, а кнопки рекламы Google нет.
var portalAdCloseSelectors = []string{
	`button[aria-label="Закрыть"]`,
	`[role="button"][aria-label="Закрыть"]`,
	`button[aria-label="Close"]`,
}

// Кнопки запуска / возврата в игру на страницах порталов (только верхняя страница):
// карточка Яндекс Игр «Играть» (на языке браузера: при проверке локализации портал переводится —
// «Ойнау», «Play», «Oyna»…; только точное совпадение, чтобы не задеть «Отключить рекламу» на любом языке;
// без апострофов и кавычек — с суффиксом « >> visible=true» они ломают разбор селектора целиком);
// окно Playgama «We skipped the ad this time — Continue playing»,
// которое появляется, когда реклама не загрузилась (в том числе в режиме «Без рекламы»).
var portalPlaySelectors = []string{
	`role=button[name=/^\s*(Играть|Ойнау|Play|Play now|Oyna|Oyna!|Грати|Гуляць|Oʻynash|Spielen|Jouer|Jugar|Gioca|Jogar|Graj|Spelen|العب|खेलें|プレイ|开始游戏|玩)\s*$/i]`,
	`role=button[name=/^\s*(Continue playing|Keep playing|Back to game|Продолжить игру|Вернуться к игре)\s*$/i]`,
	`text=/^\s*(Continue playing|Keep playing|Back to game|Продолжить игру|Вернуться к игре)\s*$/i`,
}

// Окна только порталов Playgama: «Ad blocker stops your rewards! [Skip] [Activate Ad-free]» — жмём Skip.
// «Activate Ad-free» (подписка) не нажимается никогда. На других сайтах «Skip» может значить что угодно.
var playgamaSkipSelectors = []string{
	`role=button[name=/^\s*Skip\s*$/i]`,
	`text=/^\s*Skip\s*$/i`,
}

// yandexSDKProbe отдаёт рекламные запросы Yandex Games SDK, накопленные скриптом yandexAdScript.
const yandexSDKProbe = `() => {
	const g = window.__gtYa;
	if (!g) return null;
	return { events: g.events.splice(0) };
}`

// adStuckAfter — если реклама висит дольше и закрыть не удаётся, это считается проблемой.
const adStuckAfter = 2 * time.Minute

// bridgeProbe подписывается на события рекламы Playgama Bridge (один раз) и отдаёт накопленное.
const bridgeProbe = `() => {
	const ad = window.bridge && window.bridge.advertisement;
	if (!ad) return null;
	if (!window.__gtAds) {
		const g = window.__gtAds = { interstitial: ad.interstitialState || '', rewarded: ad.rewardedState || '', events: [] };
		ad.on('interstitial_state_changed', s => { g.interstitial = s; g.events.push({ e: 'interstitial ' + s, t: Date.now() }); });
		ad.on('rewarded_state_changed', s => { g.rewarded = s; g.events.push({ e: 'rewarded ' + s, t: Date.now() }); });
	}
	const g = window.__gtAds;
	return { interstitial: g.interstitial, rewarded: g.rewarded, events: g.events.splice(0) };
}`

// adGuard следит за рекламой всю сессию и закрывает её, когда это становится возможно.
type adGuard struct {
	r *runner

	mu         sync.Mutex
	onScreen   bool
	since      time.Time
	clickedAt  time.Time // когда последний раз жали «закрыть» на текущей рекламе
	stuck      bool      // уже сообщали, что эта реклама не закрывается
	bridge     bool      // в игре найден Playgama Bridge
	rewardedAt time.Time // когда последний раз запускалась rewarded-реклама
	// когда Yandex SDK последний раз просил обычную полноэкранную рекламу (adv-show-fullscreen)
	yaFullscreenAt time.Time
	yaFrame        playwright.Frame // фрейм игры Яндекса, куда приходят adv-callback-*
	diagDone       bool             // диагностика «реклама висит» уже записана для текущей рекламы

	Shown, Closed, Stuck int
}

func (g *adGuard) loop(done <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			g.tick()
		}
	}
}

// active — реклама (или другое окно поверх игры) сейчас на экране.
func (g *adGuard) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.onScreen
}

// yandexAdOpen — портал Яндекса сообщил игре, что реклама открыта (и ещё не закрыта).
// Фрейм игры Яндекса находим по сообщениям SDK (window.__gtYaAd) и запоминаем.
func (g *adGuard) yandexAdOpen() bool {
	g.mu.Lock()
	f := g.yaFrame
	g.mu.Unlock()
	if f == nil || f.IsDetached() {
		f = nil
		for _, c := range g.r.page.Frames() {
			if c == g.r.page.MainFrame() || c.IsDetached() || !strings.Contains(c.URL(), "games.yandex.net") {
				continue
			}
			f = c
			break
		}
		if f == nil {
			return false
		}
		g.mu.Lock()
		g.yaFrame = f
		g.mu.Unlock()
	}
	v, err := f.Evaluate(`() => window.__gtYaAd || ''`)
	return err == nil && v == "open"
}

// lastRewarded — когда последний раз запускалась rewarded-реклама (по Bridge или по фрейму Google rewarded).
func (g *adGuard) lastRewarded() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rewardedAt
}

// waitClear ждёт, пока реклама уйдёт с экрана. false — не дождались.
func (g *adGuard) waitClear(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for g.active() {
		if time.Now().After(deadline) || !g.r.alive() {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
	return true
}

func (g *adGuard) stats() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return fmt.Sprintf("показано %d, закрыто ботом %d, не закрылось %d", g.Shown, g.Closed, g.Stuck)
}

func (g *adGuard) tick() {
	r := g.r
	if !r.alive() {
		return
	}
	r.clickFirstVisible([]playwright.Frame{r.page.MainFrame()}, consentSelectors, "[окно] принял cookies")
	r.clickFirstVisible([]playwright.Frame{r.page.MainFrame()}, portalPlaySelectors, "[портал] нажал кнопку возврата в игру")
	if strings.Contains(hostOf(r.page.MainFrame().URL()), "playgama.com") {
		r.clickFirstVisible([]playwright.Frame{r.page.MainFrame()}, playgamaSkipSelectors, "[портал] нажал «Skip» в окне Playgama")
	}

	// Yandex Games SDK: игра просит портал показать рекламу — запоминаем rewarded (для обхода таких кнопок).
	if v, err := r.page.MainFrame().Evaluate(yandexSDKProbe); err == nil && v != nil {
		m, _ := v.(map[string]any)
		evs, _ := m["events"].([]any)
		for _, raw := range evs {
			ev, _ := raw.(map[string]any)
			name, _ := ev["e"].(string)
			r.lg.Printf("[реклама] yandex sdk: %s", name)
			if name == "adv-show-fullscreen" {
				g.mu.Lock()
				g.yaFullscreenAt = time.Now()
				g.mu.Unlock()
			}
			if strings.Contains(name, "rewarded") {
				at := time.Now()
				if ms, ok := ev["t"].(float64); ok {
					at = time.UnixMilli(int64(ms))
				}
				g.mu.Lock()
				if at.Sub(g.rewardedAt) > 5*time.Second {
					g.rewardedAt = at
				}
				g.mu.Unlock()
			}
		}
	}

	// Состояние по Bridge.
	bridgeOpen := false
	if f := r.gameFrame(); f != nil {
		if v, err := f.Evaluate(bridgeProbe); err == nil && v != nil {
			m, _ := v.(map[string]any)
			g.mu.Lock()
			if !g.bridge {
				g.bridge = true
				r.lg.Print("[реклама] найден Playgama Bridge, слежу за его событиями")
			}
			g.mu.Unlock()
			if evs, ok := m["events"].([]any); ok {
				for _, raw := range evs {
					ev, _ := raw.(map[string]any)
					name, _ := ev["e"].(string)
					r.lg.Printf("[реклама] bridge: %s", name)
					if name == "rewarded loading" || name == "rewarded opened" {
						at := time.Now()
						if ms, ok := ev["t"].(float64); ok { // время в браузере — точнее, чем момент опроса
							at = time.UnixMilli(int64(ms))
						}
						g.mu.Lock()
						if at.Sub(g.rewardedAt) > 5*time.Second { // loading и opened одного показа — один запуск
							g.rewardedAt = at
						}
						g.mu.Unlock()
					}
				}
			}
			bridgeOpen = m["interstitial"] == "opened" || m["rewarded"] == "opened" || m["rewarded"] == "rewarded"
		}
	}
	overlay := r.adOverlayVisible()
	yaOpen := g.yandexAdOpen()
	onScreen := bridgeOpen || overlay || yaOpen

	g.mu.Lock()
	was := g.onScreen
	g.onScreen = onScreen
	if onScreen && !was {
		g.since, g.stuck, g.clickedAt, g.diagDone = time.Now(), false, time.Time{}, false
		g.Shown++
	}
	since, clickedAt := g.since, g.clickedAt
	g.mu.Unlock()

	switch {
	case onScreen && !was:
		// Игры без Bridge: rewarded узнаём по слоту рекламы Google («google_ads_iframe_/…/rewarded_…»).
		// Только по имени слота: у safeframe имя — весь их HTML, там слово rewarded бывает и в обычной рекламе.
		// Если Yandex SDK только что попросил обычную полноэкранную рекламу — это точно не rewarded.
		g.mu.Lock()
		yaFullscreen := time.Since(g.yaFullscreenAt) < 10*time.Second
		g.mu.Unlock()
		if !bridgeOpen && !yaFullscreen {
			for _, f := range r.page.Frames() {
				if f.IsDetached() || !strings.HasPrefix(f.Name(), "google_ads_iframe") || !strings.Contains(f.Name(), "rewarded") {
					continue
				}
				el, err := f.FrameElement()
				if err != nil {
					continue
				}
				visible, _ := el.IsVisible()
				el.Dispose()
				if visible {
					g.mu.Lock()
					if time.Since(g.rewardedAt) > 5*time.Second {
						g.rewardedAt = time.Now().Add(-time.Second) // опрос раз в секунду — реклама началась чуть раньше
					}
					g.mu.Unlock()
					break
				}
			}
		}
		r.lg.Printf("[реклама] на экране (bridge: %v, оверлей: %v, яндекс: %v)", bridgeOpen, overlay, yaOpen)
		r.screenshot("ad")
	case !onScreen && was:
		how := "сама"
		if !clickedAt.IsZero() {
			how = "после нажатия «закрыть»"
			g.mu.Lock()
			g.Closed++
			g.mu.Unlock()
		}
		r.lg.Printf("[реклама] ушла с экрана через %s (%s)", time.Since(since).Round(time.Second), how)
		r.focusGame() // после рекламы фокус остаётся на странице портала — возвращаем его игре
		return
	case !onScreen:
		return
	}

	// Реклама на экране — пробуем закрыть. Пока идёт отсчёт (или не выдана награда),
	// подходящей кнопки нет, и ничего не нажимается.
	if time.Since(clickedAt) > adClickPause {
		msg := fmt.Sprintf("[реклама] нажал «закрыть» через %s", time.Since(since).Round(time.Second))
		clicked := r.clickFirstVisible(r.adFrames(), adCloseSelectors, msg)
		// Реклама самого портала (промо Яндекс Игр): своей кнопки Google нет — закрываем окно портала.
		if !clicked && yaOpen && !overlay && time.Since(since) > 3*time.Second {
			clicked = r.clickFirstVisible([]playwright.Frame{r.page.MainFrame()}, portalAdCloseSelectors, msg+" (окно портала)")
		}
		if clicked {
			g.mu.Lock()
			g.clickedAt = time.Now()
			g.mu.Unlock()
		}
	}
	g.mu.Lock()
	diag := !g.diagDone && time.Since(since) > 20*time.Second
	if diag {
		g.diagDone = true
	}
	g.mu.Unlock()
	if yaOpen && !overlay && !bridgeOpen && time.Since(since) > 90*time.Second {
		g.mu.Lock()
		f := g.yaFrame
		g.mu.Unlock()
		if f != nil {
			f.Evaluate(`() => { window.__gtYaAd = 'closed'; }`)
		}
		r.lg.Print("[реклама] Яндекс не сообщил о закрытии за 90 с — считаю рекламу закрытой")
	}
	if diag { // реклама не уходит — запишем, какие кнопки видны, чтобы научить стража
		v, _ := r.page.MainFrame().Evaluate(`() => [...document.querySelectorAll('button, [role=button]')]
			.filter(e => e.getBoundingClientRect().width > 0 && getComputedStyle(e).visibility !== 'hidden')
			.map(e => (e.getAttribute('aria-label') || e.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 30) + ' .' + String(e.className).slice(0, 40))
			.filter(s => s.length > 2).slice(0, 25).join(' | ')`)
		r.lg.Printf("[реклама] висит 20 с, видимые кнопки страницы: %v", v)
		r.screenshot("ad-long")
	}
	if time.Since(since) > adStuckAfter {
		g.mu.Lock()
		first := !g.stuck
		if first {
			g.stuck = true
			g.Stuck++
		}
		g.mu.Unlock()
		if first {
			r.lg.Printf("[реклама] не удаётся закрыть %s — скриншот ad-stuck, пробую Escape", adStuckAfter)
			r.screenshot("ad-stuck")
			r.page.Keyboard().Press("Escape")
		}
	}
}

// adFrames — где искать кнопку закрытия: главная страница и все фреймы, кроме игры.
func (r *runner) adFrames() []playwright.Frame {
	game := r.gameFrame()
	var out []playwright.Frame
	for _, f := range r.page.Frames() {
		if f != game || f == r.page.MainFrame() {
			out = append(out, f)
		}
	}
	return out
}

// adOverlayVisible — на странице видна полноэкранная реклама Google (GPT) или IMA.
func (r *runner) adOverlayVisible() bool {
	v, err := r.page.MainFrame().Evaluate(`() => {
		const big = el => { const b = el.getBoundingClientRect(); const s = getComputedStyle(el);
			return b.width > innerWidth * 0.4 && b.height > innerHeight * 0.4 && s.display !== 'none' && s.visibility !== 'hidden' && +s.opacity > 0; };
		return [...document.querySelectorAll('ins[id^="gpt_unit_"], iframe[id^="google_ads_iframe"], iframe[name^="google_ads_iframe"], [id*="ima-ad-container"], .videoAdUi')].some(big);
	}`)
	return err == nil && v == true
}

// clickFirstVisible кликает первый видимый элемент по списку селекторов. true — кликнули.
func (r *runner) clickFirstVisible(frames []playwright.Frame, selectors []string, msg string) bool {
	for _, f := range frames {
		if f.IsDetached() {
			continue
		}
		for _, sel := range selectors {
			loc := f.Locator(sel + " >> visible=true").First()
			if n, err := loc.Count(); err != nil || n == 0 {
				continue
			}
			r.input.Lock()
			err := loc.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(1500)})
			r.input.Unlock()
			if err == nil {
				where := "страница"
				if f != r.page.MainFrame() {
					where = "фрейм " + shortFrame(f)
				}
				r.lg.Printf("%s (%s, %s)", msg, sel, where)
				return true
			}
		}
	}
	return false
}

func shortFrame(f playwright.Frame) string {
	if n := f.Name(); n != "" {
		if r := []rune(n); len(r) > 60 { // у рекламных safeframe имя — весь их HTML
			n = string(r[:60]) + "…"
		}
		return n
	}
	u := f.URL()
	if i := strings.Index(u, "?"); i > 0 {
		u = u[:i]
	}
	if len(u) > 60 {
		u = u[:60] + "…"
	}
	return u
}
