package domain

// Типы событий детекции. Отдельная колонка event_kind, а не object_class:
// «person» — это класс объекта, а «line» и «plate» — тип события, и в одной
// колонке они путали фильтры и статистику.
const (
	// EventKindObject — обычная детекция объекта (человек, машина, животное).
	EventKindObject = "object"
	// EventKindLine — пересечение линии.
	EventKindLine = "line"
	// EventKindFace — распознавание лица.
	EventKindFace = "face"
	// EventKindPlate — чтение номера.
	EventKindPlate = "plate"
	// EventKindAbandoned — предмет оставлен на месте и «забыт».
	EventKindAbandoned = "abandoned"
	// EventKindRemoved — предмет исчез (его унесли).
	EventKindRemoved = "removed"
	// EventKindSpeed — замер скорости машины по двум рубежам камеры.
	EventKindSpeed = "speed"
)

// EventKindFor определяет тип события по классу объекта и метаданным.
//
// Одно правило на всю систему: раньше это знание было размазано по запросам
// (в одном месте «линия — это metadata.crossing», в другом «face — это
// object_class»), и стоило добавить новый режим, как они начинали
// расходиться. Здесь же его применяет и запись события, и миграция старых
// строк — по тем же правилам.
//
// Приоритет у признаков типа, а не у класса: событие человека, пересёкшего
// линию, — это line, а не object, иначе фильтр «покажи пересечения» его не
// найдёт.
func EventKindFor(objectClass string, metadata map[string]any) string {
	switch objectClass {
	case "face":
		return EventKindFace
	case "plate":
		return EventKindPlate
	}
	if metadata != nil {
		// Скорость — раньше пересечения линии: у события замера может
		// быть и направление, но главное в нём — число, и фильтр
		// «покажи замеры скорости» должен его находить.
		if _, ok := metadata["speed_kmh"]; ok {
			return EventKindSpeed
		}
		if _, ok := metadata["crossing"]; ok {
			return EventKindLine
		}
		// Забытый предмет и его пропажа — тоже события объекта: класс
		// остаётся классом предмета (рюкзак, сумка), а тип отличает их от
		// обычной детекции того же рюкзака, стоящего в кадре.
		if _, ok := metadata["abandoned"]; ok {
			return EventKindAbandoned
		}
		if _, ok := metadata["removed"]; ok {
			return EventKindRemoved
		}
	}
	return EventKindObject
}
