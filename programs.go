package main

import "time"

// Program — режим работы бота, выбирается в интерфейсе. Различаются только настройки поведения.
type Program struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`

	Autoplay         bool          `json:"-"` // бот играет сам; иначе только держит игру открытой
	Epsilon          float64       `json:"-"` // доля случайных действий
	EdgePenalty      float64       `json:"-"` // штраф кликам у краёв экрана: там меню, пауза, настройки, подсказки
	TransitionReward float64       `json:"-"` // ценность клика, сменившего весь экран (переход в меню/другой экран)
	NoveltyBonus     float64       `json:"-"` // доплата за новый, ещё не виденный экран
	AdTestEvery      time.Duration `json:"-"` // вызывать рекламу через Bridge с этим интервалом (0 — нет)
	KeysOnly         bool          `json:"-"` // только клавиатура, мышью по игре не кликать
	Drags            bool          `json:"-"` // перетаскивать объекты (тайкуны: зоны, постройки)
	KeyMoveReward    float64       `json:"-"` // ценность клавиши, сдвинувшей весь экран (0 — по умолчанию 0.8)
	HoldMaxMs        int           `json:"-"` // максимальное удержание клавиши (0 — 1200 мс)
}

var programs = []Program{
	{
		ID:   "player",
		Name: "🎮 Игрок",
		Description: "Играет в саму игру: держится игрового поля, не ходит по меню и не трогает кнопки, " +
			"которые запускают rewarded-рекламу. Рекламу, показанную игрой, закрывает.",
		// Смена всего экрана кликом (открыл меню/темы/настройки) — штраф: Игрок не уходит с игрового поля.
		// Из меню и экрана «конец игры» он всё равно выберется: когда долго ничего не меняется, растёт доля случайного.
		Autoplay: true, Epsilon: 0.06, EdgePenalty: 0.5, TransitionReward: -0.4, NoveltyBonus: 0,
	},
	{
		ID:   "keyboard",
		Name: "🥊 Клавиатура",
		Description: "Для файтеров и аркад: играет только клавишами из шаблона (поле «Клавиши игры») — нажатия, " +
			"удержания и связки по две, жмёт все клавиши по очереди и учится, какие работают. Мышью по игре не кликает.",
		// В файтере экран меняется почти от любого нажатия — выбор держим разнообразным.
		Autoplay: true, Epsilon: 0.35, KeysOnly: true, TransitionReward: 0.5, NoveltyBonus: 0.1,
	},
	{
		ID:   "tycoon",
		Name: "🏭 Тайкун",
		Description: "Для тайкунов, ферм и кликеров: кликает по объектам и кнопкам (в том числе у краёв — там " +
			"улучшения и магазин), перетаскивает зоны и постройки, двигает камеру клавишами из шаблона короткими " +
			"нажатиями. Кнопки сброса прогресса не трогает.",
		// Сдвиг камеры меняет весь экран, но игрой не является — ценим его низко, иначе бот только крутит камеру.
		// Клик, сменивший весь экран (пауза, «Как играть»), — штраф: иначе бот учится ставить игру на паузу.
		Autoplay: true, Epsilon: 0.2, EdgePenalty: 0, TransitionReward: -0.2, NoveltyBonus: 0.1,
		Drags: true, KeyMoveReward: 0.25, HoldMaxMs: 600,
	},
	{
		ID:   "explorer",
		Name: "🧭 Исследователь",
		Description: "Обходит все экраны и кнопки — меню, настройки, магазин, режимы — чтобы проверить интерфейс " +
			"на зависания и ошибки. Кнопки rewarded-рекламы тоже обходит стороной.",
		Autoplay: true, Epsilon: 0.15, EdgePenalty: 0, TransitionReward: 0.35, NoveltyBonus: 0.15,
	},
	{
		ID:   "adcheck",
		Name: "📺 Проверка рекламы",
		Description: "Играет как «Игрок» и каждые 5 минут сам вызывает рекламу через Playgama Bridge " +
			"(по очереди interstitial и rewarded) — проверка, что игра переживает рекламу: звук, пауза, награда.",
		Autoplay: true, Epsilon: 0.06, EdgePenalty: 0.5, TransitionReward: -0.4, NoveltyBonus: 0,
		AdTestEvery: 5 * time.Minute,
	},
	{
		ID:   "watcher",
		Name: "👀 Наблюдатель",
		Description: "Ничего не нажимает: игра просто открыта всю сессию, идёт мониторинг FPS, памяти и ошибок. " +
			"Можно играть самому через живой экран.",
	},
}

func programByID(id string) Program {
	for _, p := range programs {
		if p.ID == id {
			return p
		}
	}
	return programs[0]
}

// scenario — сценарий по умолчанию для программы.
func (p Program) scenario() []Step {
	steps := []Step{{Action: "wait", Ms: 3000}, {Action: "screenshot", Name: "loaded"}}
	if p.Autoplay {
		steps = append(steps, Step{Action: "autoplay"})
	}
	return steps
}
