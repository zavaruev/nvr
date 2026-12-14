package textsearch

import "strings"

// WordsClose — слова отличаются не больше чем на одну правку.
//
// Зачем. Распознавание речи ошибается в одной букве: на живой установке
// 12.12.2026 «покажи видео с камеры забор» превратилось в «замор», и камера
// не нашлась — помощник предложил список камер вместо записи. Расстояние
// редактирования в одну правку ловит именно такие ошибки: замор/забор,
// кухня/кузня, гараж/гарах.
//
// Сравниваются только слова от четырёх букв: короткие слова вроде «двор» и
// «дверь» отличаются двумя буквами, но одну правку даёт любая пара из трёх
// букв, и совпадений было бы больше, чем смысла.
func WordsClose(a, b string) bool {
	ar := []rune(strings.ToLower(strings.TrimSpace(a)))
	br := []rune(strings.ToLower(strings.TrimSpace(b)))
	if len(ar) < 4 || len(br) < 4 {
		return false
	}
	if string(ar) == string(br) {
		return true
	}
	// Разная длина больше чем на одну правку невозможна.
	if len(ar)-len(br) > 1 || len(br)-len(ar) > 1 {
		return false
	}

	// Однопроходное сравнение: до одной замены, вставки или удаления.
	i, j, diff := 0, 0, 0
	for i < len(ar) && j < len(br) {
		if ar[i] == br[j] {
			i++
			j++
			continue
		}
		diff++
		if diff > 1 {
			return false
		}
		switch {
		case len(ar) > len(br):
			i++
		case len(br) > len(ar):
			j++
		default:
			i++
			j++
		}
	}
	return diff+(len(ar)-i)+(len(br)-j) <= 1
}
