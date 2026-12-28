/**
 * Дата и время по-человечески, в локали браузера.
 *
 * Отдельный помощник, а не `toLocaleString` на месте: одна и та же строка
 * последнего срабатывания показывается и в «Наблюдении», и в «Сценариях»,
 * и если формат разойдётся, две страницы будут говорить об одном времени
 * по-разному. Некорректную строку показываем как есть: «Invalid Date»
 * оператору ничего не объясняет.
 */
export function formatWhen(iso: string): string {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) {
    return iso
  }
  return date.toLocaleString()
}
