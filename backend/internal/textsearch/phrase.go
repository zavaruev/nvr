package textsearch

import (
	"regexp"
	"strings"
	"unicode"
)

// PhraseTokens разбивает фразу на слова для сравнения: нижний регистр,
// «ё» → «е», всё, что не буква и не цифра, — разделитель.
//
// Отдельно от нормализации номеров: у номера важны только латиница и
// цифры, а у речи — кириллица, и «Ёлка» с «елка» должны быть одним словом.
// Знаки препинания Whisper расставляет сам («Привет, это проверка.»),
// поэтому слова, а не подстрока: «караул!» обязан совпасть с «караул».
func PhraseTokens(text string) []string {
	return phraseTokens(text, false)
}

// phrasePatternTokens — то же для шаблона, но «*» остаётся частью слова:
// именно им в шаблоне задаётся «любая часть слова».
func phrasePatternTokens(text string) []string {
	return phraseTokens(text, true)
}

func phraseTokens(text string, keepStar bool) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case r == 'ё':
			cur.WriteRune('е')
		case unicode.IsLetter(r), unicode.IsDigit(r):
			cur.WriteRune(r)
		case keepStar && r == '*':
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

// PhraseMatch сообщает, содержит ли фраза шаблон.
//
// Сравнение по словам, а не по подстроке: шаблон «открой калитку» совпадёт
// с «открой калитку пожалуйста», но не с «не открывай калитку» — слова
// шаблона должны идти подряд и целиком. «*» внутри слова шаблона заменяет
// любую его часть («помог*» — «помогите», «*калит*» — «калитку»).
// Пустой шаблон или пустая фраза не совпадают ни с чем: условие по словам
// без слов иначе срабатывало бы на любую речь.
func PhraseMatch(text, pattern string) bool {
	want := phrasePatternTokens(pattern)
	if len(want) == 0 {
		return false
	}
	have := PhraseTokens(text)
	if len(have) == 0 || len(want) > len(have) {
		return false
	}
	for i := 0; i+len(want) <= len(have); i++ {
		ok := true
		for j, w := range want {
			if !phraseWordMatch(have[i+j], w) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// ruEndings — окончания, которые отбрасываются при сравнении слов.
//
// Порядок важен: длинные окончания проверяются раньше коротких, иначе «-
// ами» превратилось бы в «-ам» с хвостом. Список не претендует на полную
// морфологию русского языка (для этого нужен словарь): он разводит по
// одной основе обычные словоформы речи — «кролик», «кролика», «кроликов»,
// «кроликами», — а на незнакомых словах просто ничего не меняет.
var ruEndings = []string{
	"иями", "ями", "ами", "ией", "иях", "ого", "его", "ому", "ему",
	"ов", "ев", "ей", "ой", "ий", "ый", "ая", "яя", "ое", "ее", "ие", "ые",
	"ом", "ем", "им", "ым", "ую", "юю", "ах", "ях", "ам", "ям", "ут", "ют",
	"ит", "ет", "ат", "ят", "ла", "ло", "ли", "ть", "ти", "те", "ей",
	"а", "я", "о", "е", "ы", "и", "у", "ю", "ь", "й",
}

// stemRu отбрасывает окончание слова, оставляя основу.
//
// Считаем в буквах, а не в байтах: кириллица занимает по два байта, и
// порог «три буквы» по длине строки превратился бы в полторы буквы —
// тогда «да» и «дай» сошлись бы на одной основе. Основа короче трёх букв
// не остаётся: короткие слова иначе совпадали бы со всем подряд.
func stemRu(word string) string {
	runes := []rune(word)
	for {
		stripped := false
		for _, end := range ruEndings {
			endRunes := []rune(end)
			if len(runes) <= len(endRunes) || len(runes)-len(endRunes) < 3 {
				continue
			}
			if string(runes[len(runes)-len(endRunes):]) != end {
				continue
			}
			runes = runes[:len(runes)-len(endRunes)]
			stripped = true
			break
		}
		if !stripped {
			return string(runes)
		}
	}
}

// phraseWordMatch сравнивает слово фразы со словом шаблона.
//
// Слова сравниваются по основе: человек говорит «кролика» и «кроликов»,
// а в шаблоне пишет «кролик» — это одно и то же слово, и сценарий должен
// сработать. Точное совпадение проверяется первым: оно дешевле и не даёт
// основного пути отвалиться из-за странного слова.
func phraseWordMatch(word, pat string) bool {
	if !strings.Contains(pat, "*") {
		if word == pat {
			return true
		}
		return stemRu(word) == stemRu(pat)
	}
	// «*» — любая часть слова. Остальное экранируем: других спецсимволов
	// в шаблоне не ждём, и точка в шаблоне должна значить точку.
	expr := "^" + strings.ReplaceAll(regexp.QuoteMeta(pat), `\*`, ".*") + "$"
	re, err := regexp.Compile(expr)
	if err != nil {
		return false
	}
	return re.MatchString(word)
}
