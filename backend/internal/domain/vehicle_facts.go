package domain

import (
	"fmt"
	"strings"
)

// Словари для перевода признаков машины в человеческие фразы.
//
// Зачем переводить. Признаки приходят от модели mm2 строго латиницей и в её
// собственном словаре (`white`, `Rear`, `Van`). Промпт зрячей модели —
// русский, и английские значения в нём смешивают языки: «белый Van сзади».
// Русские названия нужны только для промпта и подписи; в метаданных события
// значения остаются как есть, потому что по ним идёт поиск и сравнение.
var (
	vehicleColorNames = map[string]string{
		"white":  "белый",
		"black":  "чёрный",
		"silver": "серебристый",
		"grey":   "серый",
		"gray":   "серый",
		"red":    "красный",
		"blue":   "синий",
		"green":  "зелёный",
		"yellow": "жёлтый",
		"orange": "оранжевый",
		"gold":   "золотистый",
		"beige":  "бежевый",
		"brown":  "коричневый",
		"purple": "фиолетовый",
		"pink":   "розовый",
		"cyan":   "голубой",
		"dark":   "тёмный",
	}
	vehicleBodyNames = map[string]string{
		"sedan":       "седан",
		"hatchback":   "хетчбэк",
		"wagon":       "универсал",
		"estate":      "универсал",
		"suv":         "внедорожник",
		"crossover":   "кроссовер",
		"van":         "фургон",
		"minivan":     "минивэн",
		"mpv":         "минивэн",
		"pickup":      "пикап",
		"truck":       "грузовик",
		"lorry":       "грузовик",
		"bus":         "автобус",
		"coupe":       "купе",
		"convertible": "кабриолет",
		"liftback":    "лифтбек",
	}
	// vehicleKindNames — словарь IR-детектора номеров (vehicle_kind в
	// метаданных). Отличается от mm2: там свой список кузовов, здесь
	// грубее и есть «мотоцикл» и «большой грузовик». «unknown» не
	// переводится вовсе — это «не понял», а не признак.
	vehicleKindNames = map[string]string{
		"sedan":      "седан",
		"suv":        "внедорожник",
		"van":        "фургон",
		"pickup":     "пикап",
		"big_truck":  "большой грузовик",
		"bus":        "автобус",
		"motorcycle": "мотоцикл",
	}
	vehicleOrientationNames = map[string]string{
		"front":     "видна спереди",
		"rear":      "видна сзади",
		"rearside":  "видна сзади сбоку",
		"frontside": "видна спереди сбоку",
		"side":      "видна сбоку",
		"back":      "видна сзади",
		"left":      "видна слева",
		"right":     "видна справа",
	}
)

// VehicleFacts переводит атрибуты машины в фразы для промпта зрячей модели.
//
// Зачем это нужно. Атрибуты и подпись считают разные модели: mm2 знает
// марку, модель и год по рамке номера, зрячая модель описывает кадр целиком
// и на мелкой машине марку путает. Если передать ей готовые признаки,
// подпись становится конкретной («белая Инфинити JX35, 2013 года, стоит
// во дворе»), а поиск по архиву — предсказуемым: в описании оказывается то
// же, что лежит в признаках.
//
// Пустой результат означает «передавать нечего»: атрибуты на камере
// выключены, машина мелкая или модель ничего не определила. Тогда промпт
// остаётся обычным, и подпись считается как раньше.
func VehicleFacts(meta map[string]any) []string {
	if len(meta) == 0 {
		return nil
	}

	color := translateVehicleWord(vehicleColorNames, vehicleText(meta, "vehicle_color"))
	makeName := vehicleText(meta, "vehicle_make")
	model := vehicleText(meta, "vehicle_model")
	body := translateVehicleWord(vehicleBodyNames, vehicleText(meta, "vehicle_body"))
	if body == "" {
		// Движок атрибутики выключен или не смог — тип кузова всё
		// равно говорит IR-детектор номеров, и подпись не должна
		// терять признак из-за того, что он с другой модели.
		// «unknown» — это «не понял», а не признак.
		if kind := strings.ToLower(vehicleText(meta, "vehicle_kind")); kind != "" && kind != "unknown" {
			body = translateVehicleWord(vehicleKindNames, kind)
		}
	}
	orientation := translateVehicleWord(vehicleOrientationNames, vehicleText(meta, "vehicle_orientation"))
	yearFrom := vehicleNumber(meta, "vehicle_year_from")
	yearTo := vehicleNumber(meta, "vehicle_year_to")

	facts := make([]string, 0, 5)
	if name := strings.TrimSpace(makeName + " " + model); name != "" {
		facts = append(facts, "марка и модель: "+name)
	}
	if color != "" {
		facts = append(facts, "цвет кузова: "+color)
	}
	if body != "" {
		facts = append(facts, "тип кузова: "+body)
	}
	if orientation != "" {
		facts = append(facts, orientation)
	}
	switch {
	case yearFrom > 0 && yearTo > 0 && yearTo != yearFrom:
		facts = append(facts, fmt.Sprintf("год выпуска: %d–%d", yearFrom, yearTo))
	case yearFrom > 0:
		facts = append(facts, fmt.Sprintf("год выпуска: %d", yearFrom))
	}

	if len(facts) == 0 {
		return nil
	}
	// Первая строка — что это вообще за описание: без неё модель принимает
	// список за часть задания и начинает его пересказывать.
	return append([]string{"признаки машины, определённые по номеру:"}, facts...)
}

// vehicleText достаёт строковый признак события.
func vehicleText(meta map[string]any, key string) string {
	if v, ok := meta[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// vehicleNumber достаёт числовой признак: JSON отдаёт числа как float64.
func vehicleNumber(meta map[string]any, key string) int {
	if v, ok := meta[key].(float64); ok {
		return int(v)
	}
	return 0
}

// translateVehicleWord переводит значение словаря модели.
//
// Незнакомое значение возвращается как есть: словарь модели шире нашего, и
// потерять признак из-за отсутствия перевода хуже, чем оставить его
// латиницей — модель поймёт и так.
func translateVehicleWord(dict map[string]string, value string) string {
	if value == "" {
		return ""
	}
	if ru, ok := dict[strings.ToLower(value)]; ok {
		return ru
	}
	return value
}
