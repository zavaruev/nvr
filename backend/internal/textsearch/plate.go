package textsearch

import "strings"

// Поиск по госномеру, набранному кириллицей.
//
// OCR пишет номер латиницей (K136TK147), а человек набирает его
// по-русски: «к136тк147». Начертание букв совпадает, а кодами строка
// разная — ILIKE не находил ничего. Здесь та же мысль, что у скелетов
// марок (vehicle.go), но проще: на номере допустим только ограниченный
// набор букв, и у каждой есть латинский аналог по начертанию
// (ГОСТ Р 50577: А, В, Е, К, М, Н, О, Р, С, Т, У, Х).

// plateVisual — соответствие русских букв номера их латинским аналогам.
var plateVisual = map[rune]rune{
	'А': 'A', 'В': 'B', 'Е': 'E', 'К': 'K', 'М': 'M', 'Н': 'H',
	'О': 'O', 'Р': 'P', 'С': 'C', 'Т': 'T', 'У': 'Y', 'Х': 'X',
}

// PlateLatin переводит запрос с номером в латинское написание.
//
// Возвращает пустую строку, если переводить нечего (в строке нет
// кириллицы из номерного набора): тогда второй вариант не нужен и
// лишнее условие только замедлило бы поиск. Результат — в верхнем
// регистре, как хранится plate_text.
func PlateLatin(text string) string {
	changed := false
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(text)) {
		if lat, ok := plateVisual[r]; ok {
			b.WriteRune(lat)
			changed = true
			continue
		}
		b.WriteRune(r)
	}
	if !changed {
		return ""
	}
	return b.String()
}

// PlateNorm приводит номер или шаблон номера к виду для сравнения.
//
// В отличие от PlateLatin (тот нужен поиску в базе и возвращает пустую
// строку, если кириллицы нет), здесь строка приводится всегда: верхний
// регистр, русские буквы-двойники заменяются латинскими (OCR пишет
// K136TK147, человек — «к136тк147»), разделители убираются, а «*»
// сохраняется — он означает любое число символов в шаблоне.
func PlateNorm(text string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(text)) {
		if lat, ok := plateVisual[r]; ok {
			b.WriteRune(lat)
			continue
		}
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '*':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// PlateMatch сообщает, подходит ли номер под шаблон.
//
// Шаблон — номер с «*» вместо любого числа символов: «А123*» — всё, что
// начинается на А123, «*147» — все номера региона 147. Сравнение идёт по
// нормализованным строкам, поэтому регистр и алфавит (кириллица против
// латиницы) не важны. Пустой номер не подходит ни под один шаблон: без
// текста номера условие по номеру не выполнено.
func PlateMatch(plate, pattern string) bool {
	p := PlateNorm(plate)
	pat := PlateNorm(pattern)
	if p == "" || pat == "" {
		return false
	}
	return wildcardMatch(p, pat)
}

// wildcardMatch проверяет, покрывает ли шаблон со «*» всю строку.
//
// Жадный алгоритм с запоминанием последней «*»: он не даёт
// экспоненциального перебора на шаблонах вида «*A*A*A*», а для коротких
// номеров быстрее рекурсии. Без «*» шаблон обязан совпасть целиком:
// «А123» не должен находить «А1234».
func wildcardMatch(s, pattern string) bool {
	si, pi := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '*' || pattern[pi] == s[si]):
			if pattern[pi] == '*' {
				star = pi
				mark = si
				pi++
				continue
			}
			si++
			pi++
		case star >= 0:
			// Вернулись к последней «*» и отдали ей ещё один символ.
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
