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
	`role=button[name=/^(Consent|Accept all|Accept|I agree|Agree|Согласен|Принять|Принять все)$/i]`,
}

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
	onScreen := bridgeOpen || overlay

	g.mu.Lock()
	was := g.onScreen
	g.onScreen = onScreen
	if onScreen && !was {
		g.since, g.stuck, g.clickedAt = time.Now(), false, time.Time{}
		g.Shown++
	}
	since, clickedAt := g.since, g.clickedAt
	g.mu.Unlock()

	switch {
	case onScreen && !was:
		// Игры без Bridge: rewarded узнаём по имени рекламного фрейма Google.
		if !bridgeOpen {
			for _, f := range r.page.Frames() {
				if !strings.Contains(f.Name(), "rewarded") || f.IsDetached() {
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
		r.lg.Printf("[реклама] на экране (bridge: %v, оверлей: %v)", bridgeOpen, overlay)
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
	if time.Since(clickedAt) > adClickPause &&
		r.clickFirstVisible(r.adFrames(), adCloseSelectors, fmt.Sprintf("[реклама] нажал «закрыть» через %s", time.Since(since).Round(time.Second))) {
		g.mu.Lock()
		g.clickedAt = time.Now()
		g.mu.Unlock()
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
