package main

import (
	"encoding/base64"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"sync"

	"github.com/mxschmitt/playwright-go"
	"gocv.io/x/gocv"
)

// Кадры для бота и скриншотов берутся из CDP-трансляции экрана (Page.startScreencast):
// браузер сам присылает кадр при каждом изменении. В отличие от page.Screenshot это не
// заставляет окно мигать в видимом режиме и не занимает по 10+ секунд на тяжёлых порталах.
type screencast struct {
	mu    sync.Mutex
	frame []byte // последний кадр, JPEG размером с окно
}

func (s *screencast) latest() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame
}

func (r *runner) startScreencast(width, height int) error {
	sess, err := r.page.Context().NewCDPSession(r.page)
	if err != nil {
		return err
	}
	sc := &screencast{}
	sess.On("Page.screencastFrame", func(p map[string]any) {
		if data, ok := p["data"].(string); ok {
			if img, err := base64.StdEncoding.DecodeString(data); err == nil {
				sc.mu.Lock()
				sc.frame = img
				sc.mu.Unlock()
				if r.live != nil {
					r.live.set(img)
				}
			}
		}
		// Без подтверждения браузер перестаёт присылать кадры. Send из обработчика события — только в горутине.
		go sess.Send("Page.screencastFrameAck", map[string]any{"sessionId": p["sessionId"]})
	})
	if _, err := sess.Send("Page.startScreencast", map[string]any{
		"format": "jpeg", "quality": 75, "maxWidth": width, "maxHeight": height, "everyNthFrame": 1,
	}); err != nil {
		return err
	}
	r.cast = sc
	return nil
}

// frameShot вырезает из последнего кадра трансляции область игры.
func (r *runner) frameShot(box *playwright.Rect) (*shot, error) {
	frame := r.cast.latest()
	if frame == nil {
		return nil, fmt.Errorf("ещё нет кадров трансляции")
	}
	img, err := gocv.IMDecode(frame, gocv.IMReadColor)
	if err != nil {
		return nil, err
	}
	defer img.Close()
	scale := float64(img.Cols()) / float64(r.viewW) // кадр может быть в другом масштабе, чем CSS-пиксели
	rect := image.Rect(int(box.X*scale), int(box.Y*scale), int((box.X+box.Width)*scale), int((box.Y+box.Height)*scale)).
		Intersect(image.Rect(0, 0, img.Cols(), img.Rows()))
	if rect.Dx() < 50 || rect.Dy() < 50 {
		return nil, fmt.Errorf("игра вне экрана")
	}
	region := img.Region(rect)
	defer region.Close()
	return newShot(region), nil
}

// saveFrame сохраняет последний кадр трансляции как скриншот. false — кадров нет.
func (r *runner) saveFrame(path string) bool {
	if r.cast == nil {
		return false
	}
	frame := r.cast.latest()
	if frame == nil {
		return false
	}
	return os.WriteFile(filepath.Clean(path), frame, 0o644) == nil
}

// Не даём странице портала прокручиваться от клавиш бота: иначе игра уезжает за экран и всё дёргается.
// Ставится во все фреймы: если фокус в iframe игры, а игра сама не отменяет прокрутку на стрелках/пробеле,
// браузер передаёт прокрутку родительской странице. preventDefault не мешает игре получать нажатия.
// Поля ввода не трогаем.
const noScrollKeysScript = `addEventListener('keydown', e => {
	const keys = [' ', 'Spacebar', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'PageUp', 'PageDown', 'Home', 'End'];
	const t = e.target;
	const editable = t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName || ''));
	if (keys.includes(e.key) && !editable) e.preventDefault();
}, true);`

// Playgama Bridge сообщает порталу о готовности игры сообщением в верхнее окно:
// postMessage({source: "GameEvents", action: "gameReady"}). Canvas появляется раньше —
// ещё под заставкой и полосой загрузки, поэтому «загружена» считаем по этому сигналу.
const gameReadyHookScript = `if (window.top === window) {
	addEventListener('message', e => {
		const d = e.data;
		if (d && typeof d === 'object' && d.source === 'GameEvents' && d.action === 'gameReady' && !window.__gtGameReady)
			window.__gtGameReady = Date.now();
	});
}`

// Yandex Games SDK просит портал показать рекламу сообщением в верхнее окно:
// {source: "YandexGamesSDK", type: "adv-manager", action: "adv-show-fullscreen" | "adv-show-rewarded-video"}.
const yandexAdScript = `if (window.top === window) {
	addEventListener('message', e => {
		const d = e.data;
		if (!d || typeof d !== 'object' || d.source !== 'YandexGamesSDK' || d.type !== 'adv-manager') return;
		if (!/^adv-show-/.test(d.action || '') || d.originMessageId) return;
		const g = window.__gtYa || (window.__gtYa = { events: [] });
		g.events.push({ e: d.action, t: Date.now() });
	});
}`

// Портал Яндекса сообщает игре, что реклама открыта/закрыта (adv-callback-open / -close). Эти сообщения
// приходят во фрейм игры — там и ловим. Так видна любая реклама Яндекса, в том числе его собственное промо,
// а не только реклама Google.
const yandexAdStateScript = `if (window.top !== window) {
	addEventListener('message', e => {
		const d = e.data;
		if (!d || typeof d !== 'object' || d.type !== 'adv-manager') return;
		const a = d.action || '';
		if (a === 'adv-callback-open') window.__gtYaAd = 'open';
		else if (/^adv-callback-(close|error|offline)/.test(a)) window.__gtYaAd = 'closed';
	});
}`

// focusGame возвращает игру в видимую область и отдаёт ей фокус клавиатуры, как сделал бы игрок.
// Порталы (Playgama) без фокуса на игре показывают «Click to keep playing» и рекламу «on return».
func (r *runner) focusGame() {
	f := r.gameFrame()
	if f == nil {
		return
	}
	if f != r.page.MainFrame() {
		// Прокручиваем родительскую страницу к самому iframe: прокрутка из чужого iframe её не двигает.
		if el, err := f.FrameElement(); err == nil {
			el.ScrollIntoViewIfNeeded(playwright.ElementHandleScrollIntoViewIfNeededOptions{Timeout: playwright.Float(2000)})
			el.Focus()
			el.Dispose()
		}
	} else {
		f.Locator(canvasSelector).First().ScrollIntoViewIfNeeded(playwright.LocatorScrollIntoViewIfNeededOptions{Timeout: playwright.Float(2000)})
	}
	f.Evaluate(`(sel) => {
		window.focus();
		const c = document.querySelector(sel);
		if (c) {
			if (!c.hasAttribute('tabindex')) c.setAttribute('tabindex', '-1');
			c.focus({ preventScroll: true });
		}
	}`, canvasSelector)
}

// gameHasFocus — фокус клавиатуры сейчас в игре.
func (r *runner) gameHasFocus() bool {
	f := r.gameFrame()
	if f == nil {
		return false
	}
	if f != r.page.MainFrame() {
		el, err := f.FrameElement()
		if err != nil {
			return false
		}
		defer el.Dispose()
		v, err := el.Evaluate(`(frame) => document.activeElement === frame && document.hasFocus()`)
		if err != nil || v != true {
			return false
		}
	}
	v, err := f.Evaluate(`() => document.hasFocus()`)
	return err == nil && v == true
}
