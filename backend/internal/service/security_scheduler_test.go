package service

import (
	"testing"
	"time"

	"github.com/nvr/backend/internal/domain"
)

func utc(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, time.UTC)
}

// Интервал через полночь — самый частый случай в охране и самый простой
// для ошибки на единицу в дне недели. Проверяем обе половины и оба края:
// ночь с пятницы на субботу должна попадать в интервал, заданный только
// на пятницу.
func TestScheduleActiveAtOvernight(t *testing.T) {
	friday := 5
	sch := domain.SecuritySchedule{
		StartTime: "22:00", EndTime: "07:00", Weekdays: []int{friday},
	}

	cases := []struct {
		name string
		at   time.Time
		want bool
	}{
		{"пятница 21:59 — ещё рано", utc(2026, 12, 11, 21, 59), false},
		{"пятница 22:00 — начало", utc(2026, 12, 11, 22, 0), true},
		{"пятница 23:30 — вечер", utc(2026, 12, 11, 23, 30), true},
		{"суббота 03:00 — та же ночь", utc(2026, 12, 12, 3, 0), true},
		{"суббота 06:59 — конец", utc(2026, 12, 12, 6, 59), true},
		{"суббота 07:00 — уже вышли", utc(2026, 12, 12, 7, 0), false},
		{"суббота 23:00 — следующая ночь, но день не тот", utc(2026, 12, 12, 23, 0), false},
		{"четверг 23:00 — день не тот", utc(2026, 12, 10, 23, 0), false},
	}
	for _, c := range cases {
		if got := scheduleActiveAt(sch, c.at); got != c.want {
			t.Errorf("%s: получено %v, ожидалось %v", c.name, got, c.want)
		}
	}
}

// Дневной интервал: границы включительно слева и исключительно справа,
// иначе в момент окончания режим переключился бы на минуту позже.
func TestScheduleActiveAtDaytime(t *testing.T) {
	sch := domain.SecuritySchedule{
		StartTime: "09:00", EndTime: "18:00", Weekdays: []int{1, 2, 3, 4, 5},
	}
	if !scheduleActiveAt(sch, utc(2026, 12, 11, 9, 0)) {
		t.Error("09:00 должен попадать в интервал")
	}
	if scheduleActiveAt(sch, utc(2026, 12, 11, 18, 0)) {
		t.Error("18:00 уже вне интервала")
	}
	if scheduleActiveAt(sch, utc(2026, 12, 13, 12, 0)) {
		t.Error("воскресенье не входит в рабочие дни")
	}
}

// Праздник отменяет и вечер, и следующее за ним утро: иначе охрана
// включалась бы в новогоднюю ночь, которую как раз исключали.
func TestScheduleExceptDateCoversOvernight(t *testing.T) {
	sch := domain.SecuritySchedule{
		StartTime: "22:00", EndTime: "07:00", Weekdays: []int{0, 1, 2, 3, 4, 5, 6},
		ExceptDates: []string{"2026-12-31"},
	}
	if scheduleActiveAt(sch, utc(2026, 12, 31, 23, 0)) {
		t.Error("31 декабря вечером охрана исключена")
	}
	if scheduleActiveAt(sch, utc(2027, 1, 1, 3, 0)) {
		t.Error("утро после исключённого дня тоже исключено")
	}
}

// Пересечения решает приоритет: новогодняя ночь перекрывает обычный
// периметр, не требуя правки основного расписания.
func TestMatchSchedulePriority(t *testing.T) {
	list := []domain.SecuritySchedule{
		{ModeCode: "perimeter", StartTime: "22:00", EndTime: "07:00",
			Weekdays: []int{5}, Priority: 0, Active: true},
		{ModeCode: "full", StartTime: "22:00", EndTime: "07:00",
			Weekdays: []int{5}, Priority: 10, Active: true},
	}
	got, ok := MatchSchedule(list, utc(2026, 12, 11, 23, 0))
	if !ok || got.ModeCode != "full" {
		t.Fatalf("ожидался full, получено %q (ok=%v)", got.ModeCode, ok)
	}

	// Выключенный интервал не участвует, даже если приоритет выше.
	list[1].Active = false
	got, ok = MatchSchedule(list, utc(2026, 12, 11, 23, 0))
	if !ok || got.ModeCode != "perimeter" {
		t.Fatalf("ожидался perimeter, получено %q (ok=%v)", got.ModeCode, ok)
	}

	// Вне всех интервалов режим не меняется — вызывающий код это проверяет
	// по ok=false.
	if _, ok := MatchSchedule(list, utc(2026, 12, 11, 12, 0)); ok {
		t.Error("днём не должно быть активного интервала")
	}
}
