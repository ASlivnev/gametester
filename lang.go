package main

import (
	"fmt"
	"strings"
	"time"
)

// yandexLangScript перехватывает YaGames.init и запоминает язык и домен, которые Яндекс SDK сообщил игре
// (ysdk.environment.i18n). Подключается только к прогонам с выбранным языком или прокси.
const yandexLangScript = `(() => {
	try {
		let real;
		const wrap = (yg) => {
			try {
				if (!yg || typeof yg.init !== 'function' || yg.__gtWrapped) return yg;
				const init = yg.init.bind(yg);
				yg.init = (...a) => {
					const p = init(...a);
					Promise.resolve(p).then((sdk) => {
						try { const i = sdk.environment.i18n; window.__gtLang = i.lang || ''; window.__gtTld = i.tld || ''; } catch (e) {}
					}, () => {});
					return p;
				};
				yg.__gtWrapped = true;
			} catch (e) {}
			return yg;
		};
		Object.defineProperty(window, 'YaGames', { configurable: true, enumerable: true, get() { return real; }, set(v) { real = wrap(v); } });
	} catch (e) {}
})();`

type frameLang struct {
	Host string `json:"host"`
	Nav  string `json:"nav"`
	HTML string `json:"html"`
	SDK  string `json:"sdk"`
	TLD  string `json:"tld"`
}

// reportLang пишет в лог язык браузера, страницы и игры; возвращает язык игры (SDK, иначе lang фрейма игры).
func (r *runner) reportLang() string {
	var all []frameLang
	deadline := time.Now().Add(15 * time.Second) // SDK может ответить чуть позже, чем игра отрисовалась
	for {
		all = all[:0]
		sdk := ""
		for _, f := range r.page.Frames() {
			v, err := f.Evaluate(`() => ({ host: location.host, nav: navigator.language, html: document.documentElement.lang || '', sdk: window.__gtLang || '', tld: window.__gtTld || '' })`)
			if err != nil {
				continue
			}
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			fl := frameLang{}
			fl.Host, _ = m["host"].(string)
			fl.Nav, _ = m["nav"].(string)
			fl.HTML, _ = m["html"].(string)
			fl.SDK, _ = m["sdk"].(string)
			fl.TLD, _ = m["tld"].(string)
			if fl.Host == "" {
				continue
			}
			all = append(all, fl)
			if fl.SDK != "" {
				sdk = fl.SDK
			}
		}
		if sdk != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	if len(all) == 0 {
		return ""
	}
	parts := []string{"браузер " + all[0].Nav}
	game := ""
	seen := map[string]bool{}
	for i, f := range all {
		if seen[f.Host] {
			continue
		}
		seen[f.Host] = true
		s := f.Host
		if f.HTML != "" {
			s += " lang=" + f.HTML
		}
		if f.SDK != "" {
			s += fmt.Sprintf(", Яндекс SDK сообщил игре язык %s (домен %s)", f.SDK, f.TLD)
			game = f.SDK
		}
		parts = append(parts, s)
		if game == "" && i > 0 && f.HTML != "" {
			game = f.HTML // фрейм игры без SDK: берём его lang
		}
		if len(parts) > 5 {
			break
		}
	}
	r.lg.Printf("язык: %s", strings.Join(parts, "; "))
	return game
}
