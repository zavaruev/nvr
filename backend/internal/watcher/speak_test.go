package watcher

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSpeakTextFor(t *testing.T) {
	f := Features{
		CameraName:    "Кухня",
		ObjectClass:   "person",
		MatchedName:   "Иван",
		PlateText:     "А123ВС",
		TriggerDetail: "человек",
		Time:          time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC),
	}

	got := speakTextFor("Внимание, {object} на камере {camera} в {time}", f)
	want := "Внимание, человек на камере Кухня в 21:05"
	if got != want {
		t.Fatalf("получено %q, ожидалось %q", got, want)
	}

	// Неизвестный класс не должен превращаться в код модели в речи.
	got = speakTextFor("Внимание, {object}", Features{ObjectClass: "bicycle"})
	if got != "Внимание," {
		t.Fatalf("неизвестный класс подставился в речь: %q", got)
	}
}

// speakTargets решает, на каких камерах звучит фраза. Ошибка здесь тихая:
// голос прозвучит не там (или не прозвучит вовсе), и человек ищет причину в
// динамике камеры. Поэтому правило проверяется тестом, а не «на слух».
func TestSpeakTargets(t *testing.T) {
	eventCamera := uuid.New()
	yard := uuid.New()
	gate := uuid.New()

	cases := []struct {
		name  string
		speak []uuid.UUID
		event uuid.UUID
		want  []uuid.UUID
	}{
		{"пусто — камера события", nil, eventCamera, []uuid.UUID{eventCamera}},
		{"выбрана своя камера", []uuid.UUID{yard}, eventCamera, []uuid.UUID{yard}},
		{"несколько камер", []uuid.UUID{yard, gate}, eventCamera, []uuid.UUID{yard, gate}},
		{"повторы убираются", []uuid.UUID{yard, yard}, eventCamera, []uuid.UUID{yard}},
		{"пустой id отбрасывается", []uuid.UUID{{}, yard}, eventCamera, []uuid.UUID{yard}},
		{"нет камеры события и нет выбора", nil, uuid.Nil, nil},
	}

	for _, c := range cases {
		got := speakTargets(Task{SpeakCameraIDs: c.speak}, c.event)
		if len(got) != len(c.want) {
			t.Fatalf("%s: получено %v, ожидалось %v", c.name, got, c.want)
		}
		for i := range c.want {
			if got[i] != c.want[i] {
				t.Fatalf("%s: получено %v, ожидалось %v", c.name, got, c.want)
			}
		}
	}
}

// wantsSpeak: озвучка звучит только когда канал выбран. Раньше фраза
// произносилась всегда, когда была задана, — и голос срабатывал там, где его
// не ждали.
func TestWantsSpeak(t *testing.T) {
	if !wantsSpeak(Task{Channels: []string{"telegram", "tts"}}) {
		t.Error("канал tts в списке — озвучивать нужно")
	}
	if wantsSpeak(Task{Channels: []string{"telegram"}}) {
		t.Error("без канала tts озвучки быть не должно")
	}
	if wantsSpeak(Task{Channel: "push"}) {
		t.Error("старая задача без tts не должна включать озвучку")
	}
	if !wantsSpeak(Task{Channel: "tts"}) {
		t.Error("канал tts в старом поле тоже означает озвучку")
	}
}
