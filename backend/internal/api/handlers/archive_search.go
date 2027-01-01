package handlers

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/nvr/backend/internal/textsearch"
)

// archiveSearch — свободный запрос оператора, разобранный на понятные
// серверу части.
//
// Это заготовка «умного поиска» по архиву: человек пишет «красная машина
// вчера вечером», а сервер должен сам решить, что искать. Пока разбор
// ограничен тем, что детектор реально сохраняет — классом объекта,
// номером и именем из справочника. Цвет, марка и прочие признаки в базе
// не хранятся, поэтому такие слова попадают в Ignored, и интерфейс честно
// предупреждает оператора, что они не учитываются.
type archiveSearch struct {
	// Query — запрос как его ввёл оператор (только обрезанный по краям).
	Query string

	// Classes — классы объектов, которые удалось выделить из запроса.
	// Пусто, если запрос не про объект (например, номер машины).
	Classes []string

	// Keywords — значимые слова запроса. По ним идёт поиск «содержит»
	// по номеру, имени из справочника и классу объекта.
	Keywords []string

	// Colors — цвета, найденные в запросе. Детектор пишет цвет объекта
	// в metadata.color («красная машина» → car + red), поэтому по нему
	// можно отбирать точно, а не «примерно похоже».
	Colors []string

	// Ignored — слова, которые распознаны как признак, но использовать
	// их нельзя: детектор их не сохраняет.
	Ignored []string

	// Vehicle — марка и модель машины латиницей, как их хранит движок
	// атрибутики. Из русского запроса их переводит модель («Тойота
	// Камри» → toyota, camry): в metadata значения латиницей, и без
	// перевода запрос по-русски не совпадёт ни с чем.
	Vehicle []string

	// Kinds — тип кузова из запроса (sedan, suv, van, ...). Его даёт
	// IR-детектор номеров — в metadata.vehicle_kind и в признаках, —
	// и он есть даже там, где выключен движок атрибутики: найти
	// «седан с номером» оператор должен по свидетельству детектора,
	// а не по марке, которой не целилась модель.
	Kinds []string

	// PlateNorm — запрос, если он похож на автомобильный номер: верхний
	// регистр, латиница вместо букв-двойников, без разделителей (тот же вид,
	// в каком номер лежит в журнале). Пусто, если запрос не про номер.
	PlateNorm string

	// PlateCore — «тело» номера, номер без кода региона. Именно оно
	// читается OCR устойчиво, а регион путается почти всегда.
	PlateCore string

	// fuzzy — можно ли спрашивать у базы похожесть номеров: для этого нужно
	// расширение pg_trgm, а у разбора запроса доступа к базе нет. Ставит
	// обработчик перед выборкой.
	fuzzy bool
}

// archiveSynonyms — стемы слов, за которыми стоит класс объекта детектора.
//
// Сравнение по началу слова, а не по целому: «машина», «машины»,
// «машиной» — один и тот же класс, а держать рядом все падежи значит
// получить список, который разойдётся с реальностью при первом же
// добавлении слова.
var archiveSynonyms = []struct {
	stems []string
	class string
}{
	{[]string{"машин", "авто", "автомобил", "car", "vehicle"}, "car"},
	{[]string{"грузовик", "фур", "truck"}, "truck"},
	{[]string{"автобус", "bus"}, "bus"},
	{[]string{"мотоцикл", "motorbike", "motorcycle"}, "motorcycle"},
	{[]string{"велосипед", "bicycle", "bike"}, "bicycle"},
	// Люди: пол и возраст детектор не различает — все они класс person,
	// но оператор пишет «женщина», «мужчина», «ребёнок», и без этих стемов
	// запрос не получал фильтра по классу вовсе.
	{[]string{"человек", "люд", "прохож", "person", "people",
		"женщин", "мужчин", "девушк", "парн", "ребен", "ребён",
		"дет", "подрост", "man", "woman", "child"}, "person"},
	// Одежда и снаряжение: их носит человек, поэтому «красное платье» без
	// слова «человек» всё равно должно искать person. Само название одежды
	// детектор не сохраняет — его уточняет CLIP на стороне векторов.
	{[]string{"плать", "куртк", "рубашк", "кофт", "футболк", "костюм",
		"жилет", "каск", "шляп", "шапк", "юбк", "шорт", "брюк",
		"джинс", "пальто", "пуховик", "кроссов", "ботин", "обув"}, "person"},
	{[]string{"кот", "кошк", "cat"}, "cat"},
	{[]string{"собак", "пёс", "пес", "dog"}, "dog"},
	{[]string{"птиц", "bird"}, "bird"},
	{[]string{"номер", "госномер", "plate"}, "plate"},
	{[]string{"лиц", "face"}, "face"},
}

// archiveColorWords — слова цвета и их имена в metadata.color.
//
// Детектор хранит английские названия (см. ai-detector/attributes.py),
// чтобы словарь запросов и данные говорили на одном языке и сравнение
// оставалось сравнением строк.
var archiveColorWords = []struct {
	stems []string
	name  string
}{
	{[]string{"красн", "алый", "бордов", "red"}, "red"},
	{[]string{"оранж", "orange"}, "orange"},
	{[]string{"жёлт", "желт", "yellow"}, "yellow"},
	{[]string{"зелён", "зелен", "green"}, "green"},
	{[]string{"голуб", "cyan", "turquoise"}, "cyan"},
	{[]string{"син", "blue"}, "blue"},
	{[]string{"фиолетов", "purple"}, "purple"},
	{[]string{"розов", "pink"}, "pink"},
	{[]string{"коричнев", "brown"}, "brown"},
	{[]string{"бел", "white"}, "white"},
	{[]string{"сер", "серебр", "grey", "gray"}, "grey"},
	{[]string{"чёрн", "черн", "black"}, "black"},
}

// archiveKindWords — слова типа кузова и их имена в metadata.vehicle_kind.
//
// Словарь IR-детектора номеров (LABELS в plate_detector_ov.py): sedan,
// suv, van, pickup и остальные. Сюда входят только те слова, которые не
// заняты классами объектов: «грузовик», «автобус» и «мотоцикл» уже
// разбираются как классы, и второй словарь отбирал бы у первого —
// тип кузова у них тот же, что и класс, поэтому отдельный разбор
// ничего не добавит.
var archiveKindWords = []struct {
	stems []string
	name  string
}{
	{[]string{"седан", "sedan"}, "sedan"},
	{[]string{"внедорожн", "кроссов", "джип", "suv"}, "suv"},
	{[]string{"минивен", "газел", "van"}, "van"},
	{[]string{"пикап", "pickup"}, "pickup"},
}

// archiveKindFor возвращает тип кузова по слову запроса.
func archiveKindFor(word string) (string, bool) {
	for _, kind := range archiveKindWords {
		for _, stem := range kind.stems {
			if strings.HasPrefix(word, stem) {
				return kind.name, true
			}
		}
	}
	return "", false
}

// parseArchiveSearch разбирает свободный запрос оператора.
//
// Пустой запрос возвращает пустую структуру: тогда ни один фильтр
// не применяется, и шкала показывает всё как обычно.
func parseArchiveSearch(raw string) archiveSearch {
	// Срезы сразу непустые: nil в JSON превращается в null, а интерфейс
	// обращается к длине списка и падал бы на пустом запросе без классов.
	parsed := archiveSearch{
		Query:   strings.TrimSpace(raw),
		Classes: []string{},
		Colors:  []string{},
		Kinds:   []string{},
		Ignored: []string{},
	}
	if parsed.Query == "" {
		return parsed
	}

	seenClass := map[string]bool{}
	seenColor := map[string]bool{}
	seenKind := map[string]bool{}

	for _, word := range strings.Fields(normalizeArchiveText(parsed.Query)) {
		// Тип кузова разбираем раньше класса: стем «кроссов» в словаре
		// класса person значит «кроссовки», и «кроссовер» без этого
		// порядка уходил бы в людей, а не в машины.
		if kind, ok := archiveKindFor(word); ok {
			if !seenKind[kind] {
				seenKind[kind] = true
				parsed.Kinds = append(parsed.Kinds, kind)
			}
			continue
		}
		if class, ok := archiveClassFor(word); ok {
			if !seenClass[class] {
				seenClass[class] = true
				parsed.Classes = append(parsed.Classes, class)
			}
			continue
		}
		// Цвет теперь не «не используется», а полноценный признак:
		// детектор пишет его в metadata.color.
		if color, ok := archiveColorFor(word); ok {
			if !seenColor[color] {
				seenColor[color] = true
				parsed.Colors = append(parsed.Colors, color)
			}
			continue
		}
		parsed.Keywords = append(parsed.Keywords, word)
	}

	parsed.PlateNorm, parsed.PlateCore = plateQueryParts(parsed.Query)
	return parsed
}

// plateFuzzyThreshold — с какой похожести номер считается тем же самым.
//
// Замерено на своих номерах (pg_trgm): варианты одного автомобиля,
// прочитанные OCR, дают 0.43–0.58 (K136TK147 против K136TK767 — 0.43,
// против K136TK74 — 0.46, против K136TK16 — 0.58), а разные номера — 0.0.
// Но одна перепутанная буква даёт 0.54 (K136TK147 против A136TK147), так
// что порог ловит и чужие номера: поэтому такие совпадения идут в выдаче
// последними и с пометкой «похожий номер», а не наравне с точными.
const plateFuzzyThreshold = 0.4

// plateQueryParts разбирает запрос как автомобильный номер.
//
// Возвращает нормализованный номер (верхний регистр, латиница вместо букв-
// двойников, без разделителей — тот же вид, в каком его хранит журнал) и
// «тело» номера — без кода региона. Пустые строки означают, что запрос не
// про номер: свободный текст вроде «красная машина» номером не считается.
//
// Зачем тело. Цифры региона OCR путает чаще всего: один и тот же автомобиль
// за неделю читается как K136TK147, K136TK74, K136TK16, K136TK767. Поиск по
// полному номеру находил только те проезды, где регион угадан так же, а по
// телу (K136TK) — все.
func plateQueryParts(query string) (norm, core string) {
	// Разделители в номере — пробел или дефис («А123ВС 77»), их и снимаем.
	// Всё остальное, что не буква и не цифра, означает, что запрос — не
	// номер: «машина К136ТК147» номером не считается.
	var compact strings.Builder
	for _, r := range strings.TrimSpace(query) {
		switch {
		case r == ' ' || r == '\t' || r == '-' || r == '\u00a0':
			continue
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z',
			r >= 'А' && r <= 'Я', r >= 'а' && r <= 'я', r == 'Ё', r == 'ё':
			compact.WriteRune(r)
		default:
			return "", ""
		}
	}
	raw := compact.String()
	norm = textsearch.PlateNorm(raw)
	// Нормализация выбрасывает буквы, у которых нет латинского двойника:
	// если что-то выброшено — это не номер.
	if len([]rune(norm)) != len([]rune(raw)) || len([]rune(norm)) < 5 {
		return "", ""
	}
	letters, digits := 0, 0
	for _, r := range norm {
		switch {
		case r >= 'A' && r <= 'Z':
			letters++
		case r >= '0' && r <= '9':
			digits++
		default:
			return "", ""
		}
	}
	// В номере есть и буквы, и цифры: «147» и «машина» номером не являются.
	if letters < 2 || digits < 2 {
		return "", ""
	}
	return norm, plateCoreOf(norm)
}

// plateCoreOf отрезает от номера код региона.
//
// Регион — цифры в хвосте номера (147, 77, 178). Если хвост цифр один или
// его нет, тело — весь номер: запрос «K136TK» ищет по началу номера, и
// это тоже полезно.
func plateCoreOf(norm string) string {
	runes := []rune(norm)
	end := len(runes)
	for end > 0 && runes[end-1] >= '0' && runes[end-1] <= '9' {
		end--
	}
	// Оставить без хвоста можно только номер, в котором остались и буквы,
	// и цифры: иначе «A12345» превратится в «A» и совпадёт со всем.
	if len(runes)-end < 2 {
		return norm
	}
	core := runes[:end]
	letters, digits := 0, 0
	for _, r := range core {
		if r >= 'A' && r <= 'Z' {
			letters++
		} else {
			digits++
		}
	}
	if letters < 2 || digits < 2 {
		return norm
	}
	return string(core)
}

// where собирает условие фильтра по разобранному запросу.
//
// alias — префикс колонок («e.» для подзапроса, "" для прямой выборки),
// nextArg — номер следующего плейсхолдера. Возвращает готовый фрагмент
// (начинается с « AND ») и аргументы к нему.
//
// Логика склейки зависит от того, что оператор написал:
//
//	«машина А123»      → (класс OR текст); свободный запрос мог быть номером
//	«красная машина»   → (класс OR текст) AND цвет — цвет обязателен
//	«красная»          → (цвет OR текст) — класс не назван
//	«седан с номером»  → (класс OR текст) AND кузов — кузов обязателен
//	«А123»            → (текст)
//
// Цвет делается обязательным только вместе с классом: «красная машина»
// — это машина И красная, а не «всё красное или всё машины».
func (s archiveSearch) where(alias string, nextArg int) (string, []any) {
	if s.Query == "" {
		return "", nil
	}

	var args []any
	var anyParts []string

	classPlaceholder := -1
	if len(s.Classes) > 0 {
		classPlaceholder = nextArg
		anyParts = append(anyParts, alias+"object_class = ANY($"+strconv.Itoa(nextArg)+")")
		args = append(args, classesWithVehicleAlias(s.Classes))
		nextArg++
	}
	colorPlaceholder := -1
	if len(s.Colors) > 0 {
		colorPlaceholder = nextArg
		// Цвет попадает в общий OR только когда класс не назван. Иначе
		// «фиолетовая машина» находила бы фиолетового человека: цвет в OR
		// сам по себе удовлетворял первую часть условия.
		if len(s.Classes) == 0 {
			anyParts = append(anyParts, colorMatchCondition(alias, nextArg))
		}
		args = append(args, s.Colors)
		nextArg++
	}
	kindPlaceholder := -1
	if len(s.Kinds) > 0 {
		kindPlaceholder = nextArg
		// В общий OR кузов попадает только без класса: один он —
		// единственный осмысленный признак запроса «седан», с классом
		// он ложился бы в OR лишней частью.
		if len(s.Classes) == 0 {
			anyParts = append(anyParts, kindMatchCondition(alias, nextArg))
		}
		args = append(args, s.Kinds)
		nextArg++
	}

	// Поиск «содержит» по классу, номеру и имени из справочника: оператор
	// часто помнит фрагмент («147», «АА47»), а не строку целиком.
	pattern := "%" + s.Query + "%"
	textPlaceholder := nextArg
	anyParts = append(anyParts,
		alias+"object_class ILIKE $"+strconv.Itoa(textPlaceholder),
		"COALESCE("+alias+"matched_name,'') ILIKE $"+strconv.Itoa(textPlaceholder),
		"COALESCE("+alias+"metadata->>'plate_text','') ILIKE $"+strconv.Itoa(textPlaceholder),
	)
	args = append(args, pattern)
	nextArg++

	// Номер, набранный кириллицей («к136тк147»), в данных лежит латиницей
	// (K136TK147): без него поиск не находил ничего.
	if strings.ContainsAny(s.Query, "0123456789") {
		if latin := textsearch.PlateLatin(s.Query); latin != "" {
			anyParts = append(anyParts,
				"COALESCE("+alias+"metadata->>'plate_text','') ILIKE $"+strconv.Itoa(nextArg))
			args = append(args, "%"+latin+"%")
			nextArg++
		}
	}

	// Номер ищем ещё и по телу — без кода региона. Регион OCR путает
	// чаще всего, и по полному номеру находились только те проезды, где
	// он угадан так же.
	if s.PlateCore != "" {
		anyParts = append(anyParts,
			"COALESCE("+alias+"metadata->>'plate_text','') LIKE $"+strconv.Itoa(nextArg))
		args = append(args, s.PlateCore+"%")
		nextArg++
	}

	// И последняя ступень — похожие номера: одна перепутанная буква
	// делает номер другим, и по точному сравнению такой проезд не
	// находится вовсе. Нужно расширение pg_trgm, поэтому условие
	// включает обработчик (s.fuzzy), а не разбор запроса.
	if s.fuzzy && s.PlateNorm != "" {
		anyParts = append(anyParts,
			"similarity(COALESCE("+alias+"metadata->>'plate_text',''), $"+strconv.Itoa(nextArg)+
				") >= "+strconv.FormatFloat(plateFuzzyThreshold, 'f', 2, 64))
		args = append(args, s.PlateNorm)
		nextArg++
	}

	// Атрибуты машины: марка, модель, тип кузова, цвет, ракурс. Ищем
	// каждым словом запроса отдельно («тойота камри» — это тойота И камри,
	// а не подстрока «тойота камри»), по строкам event_attributes с
	// префиксом vehicle_. Слова короче трёх букв пропускаем: предлог «в»
	// совпадёт с чем угодно и принесёт весь архив.
	words := strings.Fields(s.Query)
	vehicleConds := make([]string, 0, len(words))
	vehicleArgs := make([]any, 0, len(words))
	vehiclePlaceholder := nextArg
	for _, word := range words {
		if len([]rune(word)) < 3 {
			continue
		}
		vehicleConds = append(vehicleConds,
			"EXISTS (SELECT 1 FROM event_attributes va WHERE va.event_id = "+
				alias+"id AND va.name LIKE 'vehicle\\_%' AND va.value ILIKE $"+
				strconv.Itoa(vehiclePlaceholder)+")")
		vehicleArgs = append(vehicleArgs, "%"+word+"%")
		vehiclePlaceholder++
	}
	if len(vehicleConds) > 0 {
		anyParts = append(anyParts, "("+strings.Join(vehicleConds, " AND ")+")")
		args = append(args, vehicleArgs...)
		nextArg = vehiclePlaceholder
	}

	// Марка и модель, переведённые моделью из русского запроса.
	vehicleCond, vehicleArgs, vehicleNext := vehicleMatchCondition(alias, s.Vehicle, nextArg)
	if vehicleCond != "" {
		// В общий OR условие входит наравне с остальными: иначе строка с
		// совпавшей маркой не прошла бы проверку OR, где подпись по-русски
		// и текст заведомо не совпадают («тойота камри» против «Toyota
		// Camry» в подписи).
		anyParts = append(anyParts, vehicleCond)
		args = append(args, vehicleArgs...)
		nextArg = vehicleNext
	}

	// Имя или владельца из справочника ищем и по частям: оператор помнит
	// «Катя» или «Иванов», а в справочнике записано «Катя Смирнова» или
	// «Иванов И.И.». Отдельные условия — чтобы часть имени не тянула за
	// собой остальной OR и не приносила лишние кадры.
	namePlaceholder := nextArg
	parts := strings.Fields(s.Query)
	if len(parts) > 1 {
		nameConditions := make([]string, 0, len(parts))
		nameArgs := make([]any, 0, len(parts))
		for _, part := range parts {
			nameConditions = append(nameConditions,
				"COALESCE("+alias+"matched_name,'') ILIKE $"+strconv.Itoa(namePlaceholder))
			nameArgs = append(nameArgs, "%"+part+"%")
			namePlaceholder++
		}
		anyParts = append(anyParts, "("+strings.Join(nameConditions, " AND ")+")")
		args = append(args, nameArgs...)
		nextArg = namePlaceholder
	}

	// Текст ищем ещё и по описаниям кадров: «женщина в красном платье»
	// может быть найдена словами, которых нет в классе и цвете. Запрос
	// к полнотекстовому индексу с русской морфологией — поэтому падежи
	// совпадают.
	captionPlaceholder := nextArg
	anyParts = append(anyParts, captionMatchCondition(alias, captionPlaceholder))
	args = append(args, s.Query)
	nextArg++

	condition := "(" + strings.Join(anyParts, " OR ") + ")"

	// Марка или модель названа — это обязательное условие, а не «одна из
	// трактовок»: оператор, пишущий «шкода октавия», хочет эту машину, а не
	// всё, где эти слова встретились по отдельности. Без AND запрос
	// «тойота камри» приносил полсотни кадров «по смыслу»: одна совпавшая
	// подпись перебивала требование марки.
	if vehicleCond != "" {
		condition += " AND " + vehicleCond
	}

	// Цвет и класс вместе — цвет становится обязательным поверх всего
	// остального: «красная машина» значит машина И красная. Один цвет
	// без класса остаётся в общем OR, иначе запрос «красная» не нашёл бы
	// ничего: слова «красная» в metadata.color нет, там лежит «red».
	if classPlaceholder >= 0 && colorPlaceholder >= 0 {
		colorCond := colorMatchCondition(alias, colorPlaceholder)
		if hasVehicleClass(s.Classes) {
			// Цвет машины по пикселям ошибается: бордовая на пасмурном
			// кадре у классификатора становится pink, и запрос «красная
			// машина» её терял. Подпись кадра — то же описание словами
			// оператора («Красная машина на улице»), поэтому считаем её
			// подтверждением цвета. Класс при этом обязателен: иначе
			// цвет «подтвердил» бы человек из кадра, где машина просто
			// упомянута в подписи.
			if byCaption := colorCaptionCondition(alias, s.Colors, s.Classes); byCaption != "" {
				colorCond = "(" + colorCond + " OR (" +
					alias + "object_class = ANY($" + strconv.Itoa(classPlaceholder) + ") AND " +
					byCaption + "))"
			}
		}
		condition += " AND " + colorCond
	}

	// Кузов обязателен всегда, даже без класса: слово «седан» названо —
	// значит детектор обязан увидеть седан, а не «в подписи встречается
	// похожее». Цвету для этого нужен класс, кузову он безразличен.
	if kindPlaceholder >= 0 {
		condition += " AND " + kindMatchCondition(alias, kindPlaceholder)
	}

	return " AND " + condition, args
}

// vehicleColorClasses — классы транспорта, у которых цвет половины выреза
// ничего не говорит о цвете объекта.
//
// Половины придуманы для одежды человека (верх — платье, низ — брюки), а у
// машины рамка прямоугольная и захватывает фон: 29.12.2026 в верхнюю
// половину серой машины попал бордовый забор (color_top=red), в нижнюю
// половину чёрной — стоп-сигнал (color_bottom=red). После этого запрос
// «красная машина» показывал кадры, где красных машин нет вовсе. Цвет
// машины берём целиком: metadata.color, metadata.vehicle_color и признаки
// color/vehicle_color.
var vehicleColorClasses = []string{"car", "truck", "bus", "motorcycle", "bicycle", "plate"}

// hasVehicleClass сообщает, есть ли среди классов запроса транспорт.
func hasVehicleClass(classes []string) bool {
	for _, class := range classes {
		for _, vehicle := range vehicleColorClasses {
			if class == vehicle {
				return true
			}
		}
	}
	return false
}

// speechMatchCondition — условие «в сказанной фразе прозвучали слова запроса».
//
// Речь лежит в audio_events.transcript, и у неё та же беда, что у подписей
// кадров: Whisper пишет слово в том падеже, в каком его сказали («кролика»,
// «кроликов»), а оператор ищет «кролик». Поэтому полнотекстовый поиск с
// русской морфологией, а не ILIKE.
func speechMatchCondition(alias string, placeholder int) string {
	return "to_tsvector('russian', COALESCE(" + alias + "transcript, '')) @@ " +
		"websearch_to_tsquery('russian', $" + strconv.Itoa(placeholder) + ")"
}

// captionMatchCondition — условие «подпись кадра совпала с запросом».
//
// Русская морфология в индексе: падежи и окончания оператора и описания
// кадра сходятся без ручного подбора слов.
func captionMatchCondition(alias string, placeholder int) string {
	return "EXISTS (SELECT 1 FROM event_captions ec WHERE ec.event_id = " +
		alias + "id AND ec.fts @@ websearch_to_tsquery('russian', $" +
		strconv.Itoa(placeholder) + "))"
}

// colorCaptionCondition — условие «в подписи кадра цвет назван применительно
// к объекту этого класса».
//
// Сравнивается не вся фраза оператора, а слова цвета (и класса) — «красная
// машина ваз 2110» должна находить кадр «Красная машина на улице», хотя
// слов «ваз 2110» в подписи нет. Слова склеены в пару через <-> (рядом в
// тексте, в любом порядке): запрос «красная машина» подтверждается кадром
// «Красная машина на улице», но не «женщина с красным пакетом рядом с
// машиной» — там красный относится к пакету, а не к машине.
func colorCaptionCondition(alias string, colors, classes []string) string {
	pairs := make([]string, 0, 8)
	for _, color := range colors {
		for _, known := range archiveColorWords {
			if known.name != color {
				continue
			}
			for _, colorStem := range known.stems {
				for _, classStem := range classCaptionStems(classes) {
					colorWord := tsqueryStem(colorStem)
					classWord := tsqueryStem(classStem)
					pairs = append(pairs,
						"("+colorWord+" <-> "+classWord+")",
						"("+classWord+" <-> "+colorWord+")")
				}
			}
		}
	}
	if len(pairs) == 0 {
		return ""
	}
	return "EXISTS (SELECT 1 FROM event_captions cf WHERE cf.event_id = " + alias +
		"id AND cf.fts @@ to_tsquery('russian', '" + strings.Join(pairs, " | ") + "'))"
}

// classCaptionStems — стемы, которыми в подписи называют класс объекта.
//
// Берутся из того же словаря, что и разбор запроса: подпись пишет
// «машина» там, где оператор пишет «автомобиль».
func classCaptionStems(classes []string) []string {
	out := make([]string, 0, len(classes)*3)
	for _, synonym := range archiveSynonyms {
		for _, class := range classes {
			if synonym.class != class {
				continue
			}
			out = append(out, synonym.stems...)
		}
	}
	return out
}

// tsqueryStem — стем для to_tsquery.
//
// Кавычка в tsquery сломала бы весь запрос, а в словаре стемов их нет:
// подстраховка на случай правки словаря.
func tsqueryStem(stem string) string {
	return strings.ReplaceAll(stem, "'", "''")
}

// vehicleMatchCondition — условие «марка или модель машины совпала».
//
// Слова проверяются каждое отдельно: «шкода октавия» — это шкода И октавия,
// а не подстрока «шкода октавия» в одном поле. Источник один — metadata:
// поля vehicle_make и vehicle_model пишет движок mm2, а в event_attributes
// их нет (туда попадают только признаки, разрешённые настройкой приёма).
//
// Возвращает фрагмент, аргументы и номер следующего плейсхолдера: тем же
// условием пользуется векторная выдача — без него «шкода октавия» приносила
// бы полсотни машин, похожих по вектору, но другой марки.
func vehicleMatchCondition(alias string, words []string, nextArg int) (string, []any, int) {
	conds := make([]string, 0, len(words))
	args := make([]any, 0, len(words))
	for _, word := range words {
		if len([]rune(word)) < 2 {
			continue
		}
		ph := strconv.Itoa(nextArg)
		conds = append(conds,
			"(COALESCE("+alias+"metadata->>'vehicle_make','') ILIKE $"+ph+
				" OR COALESCE("+alias+"metadata->>'vehicle_model','') ILIKE $"+ph+")")
		args = append(args, "%"+word+"%")
		nextArg++
	}
	if len(conds) == 0 {
		return "", nil, nextArg
	}
	return "(" + strings.Join(conds, " AND ") + ")", args, nextArg
}

// colorMatchCondition собирает условие «цвет совпал» по всем источникам.
//
// Цвет хранится в двух местах: metadata.color — общий доминирующий цвет
// выреза, и event_attributes — цвет верхней и нижней половины объекта.
// Без второго «красное платье» находилось только когда красного было
// больше половины всего выреза: тёмные брюки и фон перебивали платье.
// Половины же для транспорта отключены — см. vehicleColorClasses.
// alias — префикс колонок ("e." или ""), placeholder — номер аргумента.
func colorMatchCondition(alias string, placeholder int) string {
	ref := "$" + strconv.Itoa(placeholder) + "::text[]"
	vehicleList := "'{" + strings.Join(vehicleColorClasses, ",") + "}'::text[]"
	return "(" + alias + "metadata->>'color' = ANY(" + ref + ")" +
		" OR " + alias + "metadata->>'vehicle_color' = ANY(" + ref + ")" +
		" OR EXISTS (SELECT 1 FROM event_attributes ca WHERE ca.event_id = " +
		alias + "id AND ca.value = ANY(" + ref + ")" +
		" AND (ca.name IN ('color', 'vehicle_color')" +
		" OR (ca.name IN ('color_top', 'color_bottom')" +
		" AND COALESCE(" + alias + "object_class, '') <> ALL(" + vehicleList + ")))))"
}

// kindMatchCondition собирает условие «тип кузова совпал» по источникам.
//
// Тип пишет IR-детектор номеров: в metadata.vehicle_kind — всегда, в
// event_attributes — когда признак прошёл настройку приёма. Без второго
// путь нашёл бы только события с настроенной атрибутикой, а детектор видит
// кузов и там, где mm2 выключен.
func kindMatchCondition(alias string, nextArg int) string {
	ref := "$" + strconv.Itoa(nextArg)
	return "(COALESCE(" + alias + "metadata->>'vehicle_kind','') = ANY(" + ref + ")" +
		" OR EXISTS (SELECT 1 FROM event_attributes ka WHERE ka.event_id = " +
		alias + "id AND ka.name = 'vehicle_kind' AND ka.value = ANY(" + ref + ")))"
}

// normalizeArchiveText приводит текст к виду, удобному для разбора:
// нижний регистр, «ё» как «е», знаки препинания — как пробелы.
func normalizeArchiveText(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r == 'ё':
			b.WriteRune('е')
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteRune(' ')
		}
	}
	return b.String()
}

// archiveClassFor возвращает класс объекта по слову запроса.
func archiveClassFor(word string) (string, bool) {
	for _, synonym := range archiveSynonyms {
		for _, stem := range synonym.stems {
			if strings.HasPrefix(word, stem) {
				return synonym.class, true
			}
		}
	}
	return "", false
}

// archiveColorFor возвращает имя цвета по слову запроса.
func archiveColorFor(word string) (string, bool) {
	for _, color := range archiveColorWords {
		for _, stem := range color.stems {
			if strings.HasPrefix(word, stem) {
				return color.name, true
			}
		}
	}
	return "", false
}

// classesWithVehicleAlias добавляет plate к классу car.
//
// Событие о номере — это тоже событие о машине: детектор пишет его
// отдельным классом, и оператор, ищущий «машину» или «белую машину», ждёт
// увидеть проезд с номером, а не только детекцию объекта «car».
func classesWithVehicleAlias(classes []string) []string {
	for _, class := range classes {
		if class == "plate" {
			return classes
		}
	}
	for _, class := range classes {
		if class == "car" {
			out := make([]string, 0, len(classes)+1)
			out = append(out, classes...)
			return append(out, "plate")
		}
	}
	return classes
}
