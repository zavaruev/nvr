package textsearch

import (
	"strings"
	"unicode"
)

// Сравнение названий марок и моделей без участия языковой модели.
//
// Зачем. Признаки машины модель mm2 отдаёт латиницей («Skoda Octavia»), а
// человек ищет по-русски: «шкода октавия». Перевод делала языковая модель
// при разборе фразы, и пока она работает, всё находилось. Когда модель
// отвечает таймаутом (на стенде 12.12.2026 — 25 секунд без ответа), разбор
// откатывается к словарю, кириллица перестаёт совпадать с латиницей, и
// поиск отвечает «таких данных нет» — при том что событие в архиве есть.
//
// Здесь то же самое делается без модели: кириллица переводится в латиницу,
// обе стороны приводятся к «скелету» из согласных, и сравниваются скелеты.
// Сравнение грубое намеренно: «шкода» → shkoda → skd и «skoda» → skd —
// одно и то же, а «октавия» → oktaviya → ktv совпадает с «octavia» → ktv.
// Именно этой пары правил достаточно, чтобы имя марки и модели находилось
// при любом написании.
//
// Ограничения, без которых метод приносил бы мусор:
//   - слова короче четырёх букв не сравниваются («к» и «c» совпадут со
//     всем);
//   - скелет короче трёх согласных не сравнивается («ва» и «vw»);
//   - сравниваются только скелеты целиком, без «содержит»: иначе «ktv»
//     нашлось бы внутри любого слова с такими согласными.

// cyrToLat — посимвольная транслитерация русского в латиницу.
//
// Таблица простая (ГОСТ-подобная), потому что полная точность здесь не
// нужна: результат всё равно проходит через скелет из согласных.
var cyrToLat = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch",
	'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// VehicleSkeleton — согласный «скелет» слова.
//
// Шаги: транслитерация кириллицы, приведение к нижнему регистру, затем
// замена неоднозначных сочетаний (ph→f, ck→k, c→k, ch→h, sh→s, w→v) и
// выброс гласных. Согласные выбраны как носители смысла: именно они
// совпадают у «шкода/skoda» и «октавия/octavia», где гласные расходятся.
func VehicleSkeleton(word string) string {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return ""
	}

	var b strings.Builder
	for _, r := range word {
		if lat, ok := cyrToLat[r]; ok {
			b.WriteString(lat)
			continue
		}
		b.WriteRune(r)
	}
	lat := b.String()

	// Неоднозначные сочетания приводим к одному виду до выброса букв:
	// иначе «ch» дал бы «c» и «h» по отдельности и склеился бы с «kh».
	replacements := []struct{ from, to string }{
		{"sch", "s"}, {"sh", "s"}, {"ch", "h"}, {"ph", "f"},
		{"ck", "k"}, {"qu", "k"}, {"x", "ks"}, {"c", "k"},
		{"w", "v"}, {"j", "y"}, {"q", "k"},
		// «Ф» и «v» взаимозаменяемы в заимствованных названиях:
		// фольксваген/volkswagen, вольво/volvo. Без этого правила
		// скелеты расходятся на первой же букве.
		{"v", "f"},
	}
	for _, r := range replacements {
		lat = strings.ReplaceAll(lat, r.from, r.to)
	}

	var out strings.Builder
	for _, r := range lat {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			continue
		}
		switch r {
		case 'a', 'e', 'i', 'o', 'u', 'y', 'ы', 'ь', 'ъ':
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

// vehicleMakeAliases — как русские названия марок пишутся латиницей.
//
// Зачем словарь, если есть скелет. Скелет сравнивает звучание и не знает
// перевода: «рено» даёт «rn», «renault» — «rnlt», и совпадения нет. У
// коротких названий гласные несут половину слова, и выбросить их нельзя.
// Словарь покрывает марки, которые встречаются в этом парке и в быту; для
// остального остаётся скелет и перевод языковой моделью, когда она жива.
var vehicleMakeAliases = map[string]string{
	"ауди":        "audi",
	"бмв":         "bmw",
	"вольво":      "volvo",
	"газ":         "gaz",
	"дайхатсу":    "daihatsu",
	"камаз":       "kamaz",
	"киа":         "kia",
	"лада":        "lada",
	"мазда":       "mazda",
	"ман":         "man",
	"мерседес":    "mercedes",
	"мицубиси":    "mitsubishi",
	"ниссан":      "nissan",
	"опель":       "opel",
	"пежо":        "peugeot",
	"рено":        "renault",
	"ситроен":     "citroen",
	"скания":      "scania",
	"субару":      "subaru",
	"сузуки":      "suzuki",
	"тесла":       "tesla",
	"тойота":      "toyota",
	"уаз":         "uaz",
	"фольксваген": "volkswagen",
	"фольцваген":  "volkswagen",
	"форд":        "ford",
	"хендай":      "hyundai",
	"хонда":       "honda",
	"хундай":      "hyundai",
	"шевроле":     "chevrolet",
	"шкода":       "skoda",
}

// VehicleWordsMatch — совпадают ли слово запроса и слово из данных.
//
// Короткие слова и слова с разным скелетом не совпадают: проверка должна
// быть точной, потому что результат идёт в поиск по всему архиву.
func VehicleWordsMatch(query, candidate string) bool {
	if len([]rune(query)) < 4 || len([]rune(candidate)) < 3 {
		return false
	}
	// Точное совпадение и вхождение проверяем до скелетов: «октавия» и
	// «октавия» — очевидный случай, и грубое сравнение здесь не нужно.
	q := strings.ToLower(strings.TrimSpace(query))
	c := strings.ToLower(strings.TrimSpace(candidate))
	if q == c || strings.Contains(c, q) {
		return true
	}
	// Марка, написание которой словарь знает точно: сравниваем по словарю,
	// а не по звучанию. «Рено» и «renault» звучание не выдаёт.
	if alias, ok := vehicleMakeAliases[q]; ok && strings.EqualFold(alias, c) {
		return true
	}
	// Обратное направление: в данных может лежать русское написание
	// (например, из подписи), а в запросе — латинское.
	if lat, ok := vehicleMakeAliases[c]; ok && strings.EqualFold(lat, q) {
		return true
	}

	qs, cs := VehicleSkeleton(q), VehicleSkeleton(c)
	if len([]rune(qs)) < 3 || len([]rune(cs)) < 3 {
		return false
	}
	return qs == cs
}

// VehicleTextMatches — есть ли слово запроса в тексте (подписи кадра).
//
// Текст сравнивается по словам: скелет подписи целиком бессмысленен, а
// «чёрный skoda octavia седан» должно совпасть со словом «октавия».
func VehicleTextMatches(query, text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	for _, field := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-'
	}) {
		if VehicleWordsMatch(query, field) {
			return true
		}
	}
	return false
}
