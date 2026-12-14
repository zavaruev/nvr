package watcher

import (
	"testing"
	"time"
)

// withinNotifyWindow решает, доставлять ли уведомление сейчас. Ошибка здесь
// тихая: задача просто молчит, и человек ищет причину в камере и детекторе.
// Поэтому окно проверяется тестом, а не «на глаз» на живой системе.
func TestWithinNotifyWindow(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 12, 12, h, m, 0, 0, time.Local)
	}
	min := func(v int) *int { return &v }

	cases := []struct {
		name string
		from *int
		to   *int
		when time.Time
		want bool
	}{
		{"без окна — всегда", nil, nil, at(3, 0), true},
		{"день: внутри", min(9 * 60), min(18 * 60), at(12, 0), true},
		{"день: до начала", min(9 * 60), min(18 * 60), at(8, 59), false},
		{"день: ровно в конце окна — уже нет", min(9 * 60), min(18 * 60), at(18, 0), false},
		{"ночь: до полуночи", min(22 * 60), min(7 * 60), at(23, 30), true},
		{"ночь: после полуночи", min(22 * 60), min(7 * 60), at(6, 0), true},
		{"ночь: днём — молчим", min(22 * 60), min(7 * 60), at(12, 0), false},
		{"только «с»", min(20 * 60), nil, at(21, 0), true},
		{"только «с»: раньше — молчим", min(20 * 60), nil, at(19, 0), false},
		{"только «до»", nil, min(6 * 60), at(5, 0), true},
		{"только «до»: позже — молчим", nil, min(6 * 60), at(8, 0), false},
		{"одинаковые границы — круглые сутки", min(10 * 60), min(10 * 60), at(15, 0), true},
	}

	for _, c := range cases {
		task := Task{NotifyFromMin: c.from, NotifyToMin: c.to}
		if got := withinNotifyWindow(task, c.when); got != c.want {
			t.Errorf("%s: получено %v, ожидалось %v", c.name, got, c.want)
		}
	}
}

// ChannelsFor решает, куда доставлять. Задачи из бота и приложения заведены
// до появления списка каналов — у них он пуст, и уведомление обязано
// продолжать приходить в прежний канал.
func TestChannelsFor(t *testing.T) {
	if got := ChannelsFor(Task{Channel: "telegram"}); len(got) != 1 || got[0] != "telegram" {
		t.Errorf("старая задача: получено %v, ожидался telegram", got)
	}
	if got := ChannelsFor(Task{Channel: "push", Channels: []string{"max", "push"}}); len(got) != 2 {
		t.Errorf("список каналов важнее одиночного поля: получено %v", got)
	}
	if got := ChannelsFor(Task{Channel: ""}); got != nil {
		t.Errorf("без каналов ожидался nil, получено %v", got)
	}
	if got := ChannelsFor(Task{Channel: "sms"}); got != nil {
		t.Errorf("неизвестный канал не должен доставляться: %v", got)
	}
}

// normalizedChannels приводится в порядок при создании: мусор в списке не
// должен превращаться в задачу, которая молча ничего не отправляет.
func TestNormalizedChannels(t *testing.T) {
	got := normalizedChannels(Input{Channels: []string{"Telegram", " telegram ", "sms", "MAX"}})
	want := []string{"telegram", "max"}
	if len(got) != len(want) {
		t.Fatalf("получено %v, ожидалось %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("получено %v, ожидалось %v", got, want)
		}
	}
	// Пустой список означает «как раньше»: канал из старого поля.
	if got := normalizedChannels(Input{Channel: "push"}); len(got) != 1 || got[0] != "push" {
		t.Errorf("пустой список каналов: получено %v, ожидался push", got)
	}
}

// clampMinutes: NULL — это «без ограничения», а не полночь. Отрицательное
// значение приходит из формы, когда человек очищает поле.
func TestClampMinutes(t *testing.T) {
	if clampMinutes(nil) != nil {
		t.Error("nil должен остаться nil")
	}
	if v := clampMinutes(new(int)); v == nil || *v != 0 {
		t.Error("0 — это полночь, а не «без ограничения»")
	}
	neg := -1
	if clampMinutes(&neg) != nil {
		t.Error("отрицательное значение означает «снять ограничение»")
	}
	big := 5000
	if v := clampMinutes(&big); v == nil || *v != 24*60-1 {
		t.Errorf("значение больше суток должно упираться в 23:59, получено %v", v)
	}
}
