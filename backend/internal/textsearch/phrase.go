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

// phraseWordMatch сравнивает слово фразы со словом шаблона.
func phraseWordMatch(word, pat string) bool {
	if !strings.Contains(pat, "*") {
		return word == pat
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
