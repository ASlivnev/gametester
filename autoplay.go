package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// Бот-исследователь: пробует клики по найденным кнопкам и по сетке, клавиши и свайпы,
// оценивает по кадрам, что из этого меняет экран и открывает новые экраны, и чаще выбирает
// полезные действия. Опыт хранится в brains/<игра>.json и копится от сессии к сессии.

const (
	gridW, gridH   = 12, 8
	settleTime     = 700 * time.Millisecond // сколько ждать реакции игры после действия
	reportInterval = time.Minute
	stuckAfter     = 25 // столько бесполезных действий подряд — «застряли»
)

// Короткие нажатия. Escape нет: в большинстве игр это пауза.
var botKeys = []string{"ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Space", "Enter"}

// Удержания — для гонок, платформеров и всего, где управление «пока держишь».
var botHolds = [][]string{
	{"ArrowUp"}, {"ArrowDown"}, {"ArrowLeft"}, {"ArrowRight"},
	{"ArrowUp", "ArrowLeft"}, {"ArrowUp", "ArrowRight"},
	{"KeyW"}, {"KeyW", "KeyA"}, {"KeyW", "KeyD"}, {"Space"},
}

type botAction struct {
	ID     string  // ключ для обучения: click:gx:gy, key:Name, hold:A+B, swipe:dir
	Kind   string  // click, key, hold, swipe
	FX, FY float64 // точка в долях canvas
	DX, DY float64 // направление свайпа
	TX, TY float64 // куда перетаскивать (drag), доли canvas
	Key    string
	Keys   []string // для hold
	HoldMs int
	Button bool // найдено как кнопка на экране
}

type actionStat struct {
	Tries  int     `json:"tries"`
	Effect float64 `json:"effect"` // скользящая оценка полезности 0..1
	Novel  int     `json:"novel"`  // сколько раз открыло новый экран
}

type brain struct {
	path     string
	Game     string                 `json:"game"`
	Sessions int                    `json:"sessions"`
	Actions  map[string]*actionStat `json:"actions"`
	Seen     map[string]bool        `json:"seenScreens"`
	// Действия, после которых игра запускала rewarded-рекламу (кнопки «подсказка за просмотр» и т.п.).
	// Бот их больше не нажимает — и в следующих сессиях тоже.
	AdButtons map[string]int `json:"adButtons"`
	// Отпечатки экранов, на которых действие запускало rewarded. Запрет действует только на похожих экранах:
	// клетка, где на одном окне была «Подсказка за рекламу», на другом окне может быть обычной «OK».
	// Старые запреты без отпечатков — мягкие: обходятся, пока бот не застрял.
	AdScreens  map[string][]string `json:"adScreens,omitempty"`
	noEffect   map[string]int      // экран|действие → сколько раз ничего не дало (только в этой сессии)
	liftedBans int                 // сколько старых запретов без привязки к экрану снято при загрузке
	// экран → сколько действий подряд на нём ничего не изменили (только в этой сессии)
	screenFails map[string]int
}

// similarScreens — отпечатки (shot.hash) почти совпадают: отличается не больше 1/6 клеток 16×9.
func similarScreens(a, b string) bool {
	x, err1 := hex.DecodeString(a)
	y, err2 := hex.DecodeString(b)
	if err1 != nil || err2 != nil || len(x) != len(y) {
		return false
	}
	diff := 0
	for i := range x {
		for v := x[i] ^ y[i]; v != 0; v >>= 2 {
			if v&3 != 0 {
				diff++
			}
		}
	}
	return diff <= len(x)*4/6
}

// adBanned — действие запускало rewarded на похожем экране (или это старый запрет без отпечатка, и бот не застрял).
func (b *brain) adBanned(id, state string, stuck bool) bool {
	if b.AdButtons[id] == 0 {
		return false
	}
	screens := b.AdScreens[id]
	if len(screens) == 0 {
		return !stuck || strings.HasPrefix(id, "text:")
	}
	for _, s := range screens {
		if similarScreens(s, state) {
			return true
		}
	}
	return false
}

// brainPath — файл опыта для игры и программы. У программ разные цели (Исследователя поощряют
// за хождение по меню, Игрока — наоборот), поэтому и опыт у них раздельный.
func brainPath(dir, gameURL, program string) string {
	u, err := url.Parse(gameURL)
	key := gameURL
	if err == nil {
		key = u.Host + u.Path
	}
	sum := sha1.Sum([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(sum[:6])+"-"+program+".json")
}

// templateBrainPath — опыт шаблона игры (не зависит от ссылки).
func templateBrainPath(dir, templateID, program string) string {
	return filepath.Join(dir, "tpl-"+templateID+"-"+program+".json")
}

func loadBrain(path, game string) *brain {
	b := &brain{path: path, Game: game, Actions: map[string]*actionStat{}, Seen: map[string]bool{}}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, b)
	}
	if b.Actions == nil {
		b.Actions = map[string]*actionStat{}
	}
	if b.Seen == nil {
		b.Seen = map[string]bool{}
	}
	if b.AdButtons == nil {
		b.AdButtons = map[string]int{}
	}
	if b.AdScreens == nil {
		b.AdScreens = map[string][]string{}
	}
	// Старые запреты кликов без отпечатка экрана снимаем: они запрещали клетку на любом экране
	// (в Word builder — «OK» на окне слова, потому что там же была «Get it» подсказки). Если кнопка
	// действительно рекламная, бот один раз это увидит и запомнит уже с привязкой к экрану.
	for id := range b.AdButtons {
		if len(b.AdScreens[id]) == 0 && !strings.HasPrefix(id, "text:") {
			delete(b.AdButtons, id)
			if s := b.Actions[id]; s != nil {
				s.Effect = 0.6
			}
			b.liftedBans++
		}
	}
	b.noEffect = map[string]int{}
	b.screenFails = map[string]int{}
	return b
}

func (b *brain) save() error {
	if len(b.Seen) > 20000 { // память об экранах ограничена
		b.Seen = map[string]bool{}
	}
	data, err := json.MarshalIndent(b, "", " ")
	if err != nil {
		return err
	}
	return writeFileAtomic(b.path, data)
}

func (b *brain) stat(id string) *actionStat {
	s := b.Actions[id]
	if s == nil {
		s = &actionStat{Effect: 0.6}
		b.Actions[id] = s
	}
	return s
}

// atEdge — точка у края экрана игры: там обычно меню, пауза, настройки, подсказки, а не игровое поле.
func (a botAction) atEdge() bool {
	if a.Kind != "click" && a.Kind != "swipe" {
		return false
	}
	return a.FX < 0.16 || a.FX > 0.85 || a.FY < 0.15 || a.FY > 0.9
}

func (b *brain) choose(cands []botAction, state string, eps float64, prog Program, rng *rand.Rand, stuck bool) botAction {
	// Кнопки, запускающие rewarded-рекламу на этом экране, не выбираются вообще — даже случайно.
	allowed := cands[:0:0]
	for _, a := range cands {
		if !b.adBanned(a.ID, state, stuck) {
			allowed = append(allowed, a)
		}
	}
	if len(allowed) == 0 {
		allowed = cands
	}
	cands = allowed
	if rng.Float64() < eps {
		// Случайное — но не то, что уже не раз доказало вред (у Игрока: увод в меню).
		var safe []botAction
		for _, a := range cands {
			if s := b.Actions[a.ID]; s == nil || s.Tries < 2 || s.Effect >= 0 {
				safe = append(safe, a)
			}
		}
		if len(safe) > 0 {
			return safe[rng.Intn(len(safe))]
		}
		return cands[rng.Intn(len(cands))]
	}
	total := 0
	for _, s := range b.Actions {
		total += s.Tries
	}
	best, bestScore := cands[0], math.Inf(-1)
	for _, a := range cands {
		s := b.Actions[a.ID]
		if s == nil {
			s = &actionStat{Effect: 0.6} // оптимизм к неопробованному — чтобы бот его попробовал
		}
		score := s.Effect + 0.25*math.Sqrt(math.Log(float64(total)+2)/float64(s.Tries+1))
		if a.Button {
			score += 0.15
			// На этом экране уже ничего не срабатывает — скорее всего, окно ждёт кнопку («OK», «Далее»):
			// найденные кнопки, которые здесь ещё не пробовали, — в первую очередь.
			if stuckHere := b.screenFails[state]; stuckHere >= 3 && b.noEffect[state+"|"+a.ID] == 0 && a.Kind == "click" {
				score += 0.6
			}
		}
		if a.atEdge() {
			score -= prog.EdgePenalty
		}
		score -= 0.4 * math.Min(2, float64(b.noEffect[state+"|"+a.ID]))
		score += 0.05 * rng.Float64()
		if score > bestScore {
			best, bestScore = a, score
		}
	}
	return best
}

// learn обновляет оценку действия. change — доля изменившегося экрана сверх фонового шума.
//
// Локальное изменение (поставил фигуру, сдвинул персонажа, открыл плитку) — это игра, оно ценится
// выше всего. Смена почти всего экрана — переход в меню/другой экран: полезно для исследования,
// но если ценить его так же, бот будет бесконечно бегать по меню вместо игры.
func (b *brain) learn(a botAction, state string, change float64, novel bool, prog Program) {
	s := b.stat(a.ID)
	s.Tries++
	var reward float64
	switch {
	case change < 0.005:
		reward = 0
	case change < 0.35:
		reward = 0.6 + 0.4*math.Min(1, change/0.05)
	case a.Kind == "key" || a.Kind == "hold":
		// клавиши меню почти не листают: смена всего кадра — это движение в 3D-игре
		// (но в тайкуне это просто сдвиг камеры — там программа ценит его ниже)
		reward = 0.8
		if prog.KeyMoveReward > 0 {
			reward = prog.KeyMoveReward
		}
	default:
		reward = prog.TransitionReward
	}
	if novel {
		s.Novel++
		reward = math.Min(1, reward+prog.NoveltyBonus)
	}
	// Тайкун: клавиши и свайпы — это камера. Сколько бы ни менялось на экране, камера не игра:
	// без потолка бот только и крутит её, уводя поле из кадра.
	if prog.KeyMoveReward > 0 && prog.Drags && (a.Kind == "key" || a.Kind == "hold" || a.Kind == "swipe") {
		reward = math.Min(reward, prog.KeyMoveReward)
	}
	alpha := math.Max(0.1, 1/float64(s.Tries))
	s.Effect = s.Effect*(1-alpha) + reward*alpha
	if change < 0.005 {
		if len(b.noEffect) > 5000 {
			b.noEffect = map[string]int{}
		}
		b.noEffect[state+"|"+a.ID]++
		if len(b.screenFails) > 2000 {
			b.screenFails = map[string]int{}
		}
		b.screenFails[state]++
	} else {
		delete(b.screenFails, state)
	}
}

func (b *brain) top(n int) string {
	type kv struct {
		id string
		s  *actionStat
	}
	var list []kv
	for id, s := range b.Actions {
		if s.Tries >= 3 {
			list = append(list, kv{id, s})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].s.Effect > list[j].s.Effect })
	var parts []string
	for _, e := range list[:min(n, len(list))] {
		parts = append(parts, fmt.Sprintf("%s %.2f", e.id, e.s.Effect))
	}
	return strings.Join(parts, ", ")
}

func cellID(fx, fy float64) string {
	gx := min(gridW-1, int(fx*gridW))
	gy := min(gridH-1, int(fy*gridH))
	return fmt.Sprintf("click:%d:%d", gx, gy)
}

// keyCandidates — действия из клавиш шаблона: нажатия, удержания и связки по две (направление + удар).
func keyCandidates(keys []string, rng *rand.Rand, holdMax int) []botAction {
	var out []botAction
	hold := func(lo int) int { return lo + rng.Intn(max(1, holdMax-lo)) }
	for _, k := range keys {
		out = append(out,
			botAction{ID: "key:" + k, Kind: "key", Key: k},
			botAction{ID: "hold:" + k, Kind: "hold", Keys: []string{k}, HoldMs: hold(200)})
	}
	for i := 0; i < 6 && len(keys) > 1; i++ {
		a, b := keys[rng.Intn(len(keys))], keys[rng.Intn(len(keys))]
		if a != b {
			out = append(out, botAction{ID: "hold:" + a + "+" + b, Kind: "hold", Keys: []string{a, b}, HoldMs: hold(200)})
		}
	}
	return out
}

func candidates(s *shot, rng *rand.Rand, keys []string, prog Program) []botAction {
	holdMax := prog.HoldMaxMs
	if holdMax == 0 {
		holdMax = 1200
	}
	if prog.KeysOnly { // программа «Клавиатура»: только клавиши (из шаблона или стандартные)
		if len(keys) == 0 {
			keys = append([]string{"ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight", "Space", "Enter"}, "KeyZ", "KeyX", "KeyC")
		}
		return keyCandidates(keys, rng, holdMax)
	}
	w, h := s.size()
	var out []botAction
	var objects [][2]float64 // центры найденных объектов — для перетаскиваний
	for _, r := range s.buttons() {
		fx := float64(r.Min.X+r.Max.X) / 2 / float64(w)
		fy := float64(r.Min.Y+r.Max.Y) / 2 / float64(h)
		out = append(out, botAction{ID: cellID(fx, fy), Kind: "click", FX: fx, FY: fy, Button: true})
		objects = append(objects, [2]float64{fx, fy})
	}
	// Тайкуны: перетащить объект (зону, постройку) на другой объект или в случайное место.
	// ID — клетка старта и грубая (4×3) клетка финиша: так опыт обобщается между похожими перетаскиваниями.
	if prog.Drags && len(objects) > 0 {
		for range 10 {
			from := objects[rng.Intn(len(objects))]
			to := [2]float64{0.1 + 0.8*rng.Float64(), 0.1 + 0.8*rng.Float64()}
			if len(objects) > 1 && rng.Intn(10) < 7 { // чаще «объект → объект»: зона продажи → метка
				to = objects[rng.Intn(len(objects))]
			}
			if math.Abs(from[0]-to[0])+math.Abs(from[1]-to[1]) < 0.1 {
				continue
			}
			id := fmt.Sprintf("drag:%s>%d:%d", strings.TrimPrefix(cellID(from[0], from[1]), "click:"),
				min(3, int(to[0]*4)), min(2, int(to[1]*3)))
			out = append(out, botAction{ID: id, Kind: "drag", FX: from[0], FY: from[1], TX: to[0], TY: to[1], Button: true})
		}
	}
	for range 10 {
		fx := (float64(rng.Intn(gridW)) + 0.3 + 0.4*rng.Float64()) / gridW
		fy := (float64(rng.Intn(gridH)) + 0.3 + 0.4*rng.Float64()) / gridH
		out = append(out, botAction{ID: cellID(fx, fy), Kind: "click", FX: fx, FY: fy})
	}
	if len(keys) > 0 { // у игры свои клавиши — вместо стандартного набора
		out = append(out, keyCandidates(keys, rng, holdMax)...)
	} else {
		for _, k := range botKeys {
			out = append(out, botAction{ID: "key:" + k, Kind: "key", Key: k})
		}
		for _, keys := range botHolds {
			out = append(out, botAction{ID: "hold:" + strings.Join(keys, "+"), Kind: "hold", Keys: keys, HoldMs: 600 + rng.Intn(max(1, min(1400, holdMax-600)))})
		}
	}

	for _, d := range []struct {
		name   string
		dx, dy float64
	}{{"left", -1, 0}, {"right", 1, 0}, {"up", 0, -1}, {"down", 0, 1}} {
		out = append(out, botAction{ID: "swipe:" + d.name, Kind: "swipe",
			FX: 0.35 + 0.3*rng.Float64(), FY: 0.35 + 0.3*rng.Float64(), DX: d.dx * 0.25, DY: d.dy * 0.25})
	}
	return out
}

// grab снимает кадр области игры. Если игра уехала за край окна — возвращает её на место.
func (r *runner) grab() (*shot, *playwright.Rect, error) {
	box, err := r.canvasBox()
	if err != nil {
		return nil, nil, err
	}
	if box.Y < -1 || box.X < -1 || box.Y+box.Height > float64(r.viewH)+1 {
		r.lg.Print("[бот] игра не целиком на экране — возвращаю её в окно")
		r.focusGame()
		if box, err = r.canvasBox(); err != nil {
			return nil, nil, err
		}
		if box.Y < -1 || box.Y+box.Height > float64(r.viewH)+1 {
			return nil, nil, fmt.Errorf("игра не помещается в окно")
		}
	}
	if r.cast != nil {
		if s, err := r.frameShot(box); err == nil {
			return s, box, nil
		}
	}
	img, err := r.page.Screenshot(playwright.PageScreenshotOptions{
		Clip:    box,
		Type:    playwright.ScreenshotTypeJpeg,
		Quality: playwright.Int(70),
	})
	if err != nil {
		return nil, nil, err
	}
	s, err := decodeShot(img)
	return s, box, err
}

func (r *runner) perform(a botAction, box *playwright.Rect) error {
	r.input.Lock()
	defer r.input.Unlock()
	mouse := r.page.Mouse()
	x, y := box.X+box.Width*a.FX, box.Y+box.Height*a.FY
	switch a.Kind {
	case "key":
		if !r.gameHasFocus() { // иначе клавиши получит страница портала, а не игра
			r.focusGame()
		}
		return r.page.Keyboard().Press(a.Key, playwright.KeyboardPressOptions{Delay: playwright.Float(120)})
	case "hold":
		if !r.gameHasFocus() {
			r.focusGame()
		}
		kb := r.page.Keyboard()
		for _, k := range a.Keys {
			kb.Down(k)
		}
		r.page.WaitForTimeout(float64(a.HoldMs))
		for i := len(a.Keys) - 1; i >= 0; i-- {
			kb.Up(a.Keys[i])
		}
		return nil
	case "click":
		if !r.pointClear(x, y) {
			return errBlocked
		}
		mouse.Move(x, y)
		mouse.Down()
		r.page.WaitForTimeout(80)
		return mouse.Up()
	case "drag": // перетаскивание объекта: нажать, плавно довести, отпустить
		x2, y2 := box.X+box.Width*a.TX, box.Y+box.Height*a.TY
		if !r.pointClear(x, y) || !r.pointClear(x2, y2) {
			return errBlocked
		}
		mouse.Move(x, y)
		mouse.Down()
		r.page.WaitForTimeout(120)
		mouse.Move(x2, y2, playwright.MouseMoveOptions{Steps: playwright.Int(20)})
		r.page.WaitForTimeout(120)
		return mouse.Up()
	case "swipe":
		x2, y2 := x+box.Width*a.DX, y+box.Height*a.DY
		if !r.pointClear(x, y) || !r.pointClear(x2, y2) {
			return errBlocked
		}
		mouse.Move(x, y)
		mouse.Down()
		mouse.Move(x2, y2, playwright.MouseMoveOptions{Steps: playwright.Int(8)})
		return mouse.Up()
	}
	return fmt.Errorf("неизвестное действие бота %q", a.Kind)
}

var errBlocked = fmt.Errorf("точка перекрыта")

// diagnoseOverlay — клики бота долго упираются в перекрытие: пишет в лог, что лежит поверх центра игры,
// и пробует кнопки возврата в игру на странице портала (окна вида «Continue playing»).
func (r *runner) diagnoseOverlay(box *playwright.Rect, shot bool) {
	v, _ := r.page.MainFrame().Evaluate(`([x, y]) => {
		const e = document.elementFromPoint(x, y);
		if (!e) return '';
		const box = e.closest('[class]') || e;
		return e.tagName + '.' + String(box.className).slice(0, 50) + ' «' + (box.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 80) + '»';
	}`, []float64{box.X + box.Width/2, box.Y + box.Height/2})
	r.lg.Printf("[бот] клики 20 раз подряд упираются в перекрытие; поверх игры: %v", v)
	if shot {
		r.screenshot("blocked")
	}
	if r.clickFirstVisible([]playwright.Frame{r.page.MainFrame()}, portalPlaySelectors, "[портал] нажал кнопку возврата в игру") {
		return
	}
	r.tryContinue(func(string) bool { return false })
}

// autoplay — бот играет сам до момента until.
func (r *runner) autoplay(until time.Time) error {
	b := loadBrain(r.brainPath, r.url)
	b.Sessions++
	defer func() {
		if err := b.save(); err != nil {
			r.lg.Printf("[бот] не удалось сохранить опыт: %v", err)
		}
	}()
	r.lg.Printf("[бот] начинаю играть до %s; опыт: %d сессий, %d действий изучено, %d экранов знакомо",
		until.Format("15:04:05"), b.Sessions-1, len(b.Actions), len(b.Seen))

	prog := r.prog
	r.lg.Printf("[бот] программа: %s", prog.Name)
	if b.liftedBans > 0 {
		r.lg.Printf("[бот] снял %d старых запретов rewarded без привязки к экрану", b.liftedBans)
	}
	if len(b.AdButtons) > 0 {
		r.lg.Printf("[бот] не нажимаю %d действий, которые раньше запускали rewarded-рекламу (на своих экранах)", len(b.AdButtons))
	}
	r.focusGame()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	noise := 0.0
	var actions, effective, novelScreens, streak, boostLeft, grabErrors, blocked, blockedStreak, adTests int
	lastReport, lastSave, lastStuckShot, lastAdTest, lastBlockedShot := time.Now(), time.Now(), time.Time{}, time.Now(), time.Time{}
	start := time.Now()

	// Недавние действия — чтобы понять, какое из них запустило rewarded-рекламу.
	type done struct {
		a     botAction
		at    time.Time
		state string // отпечаток экрана, на котором действие сделано
	}
	var recent []done
	seenRewarded := r.ads.lastRewarded()
	checkRewarded := func() {
		t := r.ads.lastRewarded()
		if !t.After(seenRewarded) {
			return
		}
		seenRewarded = t
		for i := len(recent) - 1; i >= 0; i-- { // последнее действие, начатое до запуска рекламы
			d := recent[i]
			if d.at.Before(t.Add(200*time.Millisecond)) && t.Sub(d.at) < 3*time.Second {
				b.AdButtons[d.a.ID]++
				if d.state != "" && len(b.AdScreens[d.a.ID]) < 20 {
					b.AdScreens[d.a.ID] = append(b.AdScreens[d.a.ID], d.state)
				}
				b.stat(d.a.ID).Effect = 0
				r.lg.Printf("[бот] действие %s запустило rewarded-рекламу — на этом экране больше его не нажимаю", d.a.ID)
				r.screenshot("rewarded-button")
				break
			}
		}
		recent = recent[:0]
	}

	for time.Now().Before(until) && r.alive() {
		checkRewarded()
		if r.ads.active() {
			r.ads.waitClear(adStuckAfter + 30*time.Second)
			continue
		}
		if prog.AdTestEvery > 0 && time.Since(lastAdTest) >= prog.AdTestEvery {
			lastAdTest = time.Now()
			kind := "interstitial"
			if adTests%2 == 1 {
				kind = "rewarded"
			}
			adTests++
			r.lg.Printf("[проверка рекламы] вызываю %s через Playgama Bridge", kind)
			if err := r.showAd(kind); err != nil {
				r.lg.Printf("[проверка рекламы] не получилось: %v", err)
			}
			recent = recent[:0] // эту рекламу вызвали мы, а не кнопка в игре
			seenRewarded = time.Now().Add(3 * time.Second)
			r.page.WaitForTimeout(3000)
			continue
		}
		cur, box, err := r.grab()
		if err != nil {
			if grabErrors++; grabErrors > 20 {
				return fmt.Errorf("бот не может снять кадр игры: %w", err)
			}
			r.page.WaitForTimeout(1000)
			continue
		}
		grabErrors = 0

		// Время от времени меряем фоновый шум (анимации без участия бота).
		if actions%10 == 0 {
			r.page.WaitForTimeout(float64(settleTime.Milliseconds()))
			if idle, _, err := r.grab(); err == nil {
				d := diffRatio(cur, idle)
				if actions == 0 {
					noise = d
				} else {
					noise = 0.7*noise + 0.3*d
				}
				cur.Close()
				cur = idle
			}
		}

		state := cur.hash()
		if !b.Seen[state] {
			b.Seen[state] = true
		}
		eps := prog.Epsilon
		if boostLeft > 0 { // застряли — больше случайного (Игроку — умеренно, чтобы не уходил в меню)
			eps, boostLeft = math.Min(0.6, prog.Epsilon*5), boostLeft-1
		}
		a := b.choose(candidates(cur, rng, r.keys, prog), state, eps, prog, rng, boostLeft > 0)
		recent = append(recent, done{a, time.Now(), state})
		if len(recent) > 8 {
			recent = recent[1:]
		}
		if err := r.perform(a, box); err != nil {
			cur.Close()
			if err == errBlocked { // что-то поверх игры — пусть страж рекламы разберётся
				blocked++
				blockedStreak++
				if blockedStreak%20 == 0 { // долго перекрыто — разберёмся, что это, и попробуем закрыть
					r.diagnoseOverlay(box, time.Since(lastBlockedShot) > 5*time.Minute)
					if time.Since(lastBlockedShot) > 5*time.Minute {
						lastBlockedShot = time.Now()
					}
				}
				r.focusGame()
				r.page.WaitForTimeout(1000)
				continue
			}
			blockedStreak = 0
			return err
		}
		actions++
		r.page.WaitForTimeout(float64(settleTime.Milliseconds()))

		after, _, err := r.grab()
		if err != nil {
			cur.Close()
			continue
		}
		change := math.Max(0, diffRatio(cur, after)-noise*1.2)
		afterState := after.hash()
		novel := !b.Seen[afterState]
		if novel {
			b.Seen[afterState] = true
			novelScreens++
		}
		b.learn(a, state, change, novel, prog)
		cur.Close()
		after.Close()

		if change >= 0.005 || novel {
			effective++
			streak = 0
		} else if streak++; streak == 8 || streak >= stuckAfter {
			// Возможно, игра ждёт HTML-кнопку («Продолжить» после проигрыша) — пробуем её.
			// Кнопки, после которых запускалась rewarded-реклама, не нажимаем.
			at := time.Now()
			if text := r.tryContinue(func(t string) bool { return b.AdButtons["text:"+t] > 0 }); text != "" {
				recent = append(recent, done{botAction{ID: "text:" + text, Kind: "text"}, at, ""})
				streak = 0
				r.page.WaitForTimeout(1500)
			}
		}
		if streak >= stuckAfter {
			streak, boostLeft = 0, 15
			r.lg.Printf("[бот] %d действий подряд ничего не меняют — пробую больше случайного", stuckAfter)
			if time.Since(lastStuckShot) > 5*time.Minute {
				lastStuckShot = time.Now()
				r.screenshot("bot-stuck")
			}
		}

		if time.Since(lastReport) >= reportInterval {
			lastReport = time.Now()
			r.lg.Printf("[бот %s] действий %d (полезных %d%%), новых экранов %d, кликов в перекрытую точку %d, фон %.1f%%; лучшие: %s",
				fmtDuration(time.Since(start)), actions, 100*effective/max(actions, 1), novelScreens, blocked, noise*100, b.top(4))
		}
		if time.Since(lastSave) >= 5*time.Minute {
			lastSave = time.Now()
			b.save()
		}
	}
	checkRewarded()
	r.botActions += actions
	r.lg.Printf("[бот] закончил: действий %d (полезных %d%%), новых экранов %d; лучшие: %s; не нажимаю (rewarded): %d",
		actions, 100*effective/max(actions, 1), novelScreens, b.top(6), len(b.AdButtons))
	return nil
}
