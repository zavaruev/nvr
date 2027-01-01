package caption

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/live"
	"github.com/nvr/backend/internal/llm"
)

// recorder — подписка на шину событий для проверки публикации.
type recorder struct {
	events []live.Event
}

func (r *recorder) Publish(ev live.Event) {
	r.events = append(r.events, ev)
}

// Готовая подпись уходит в поток отдельным событием caption: клиент ищет
// по event_id уже показанную карточку тревоги, поэтому без идентификатора
// и камеры событие бесполезно — чужие камеры поток отсеивает по camera_id.
func TestNotifyPublishesCaptionEvent(t *testing.T) {
	rec := &recorder{}
	client := &Client{}
	client.WithPublisher(rec)

	eventID := uuid.New()
	client.notify(eventID, "cam-1", "женщина в красном платье у калитки")

	if len(rec.events) != 1 {
		t.Fatalf("опубликовано событий: %d, ожидалось 1", len(rec.events))
	}
	ev := rec.events[0]
	if ev.Type != "caption" {
		t.Errorf("тип события: %q, ожидался caption", ev.Type)
	}
	if ev.EventID != eventID.String() {
		t.Errorf("event_id: %q, ожидался %q", ev.EventID, eventID.String())
	}
	if ev.CameraID != "cam-1" {
		t.Errorf("camera_id: %q, ожидался cam-1", ev.CameraID)
	}
	if ev.Caption == "" {
		t.Error("подпись не попала в событие")
	}
}

// Клиент без шины и nil-клиент не должны падать: подписи могут быть
// включены ради архива, без потока событий.
func TestNotifyWithoutPublisher(t *testing.T) {
	client := &Client{}
	client.notify(uuid.New(), "cam-1", "текст")

	var nilClient *Client
	nilClient.notify(uuid.New(), "cam-1", "текст")
}

func TestBackfillGuard(t *testing.T) {
	// Пустой клиент и нулевой лимит не должны ничего делать: дозаполнение
	// вызывается фоновым циклом, и паника там осталась бы незамеченной
	// до следующего прохода.
	var nilClient *Client
	if n, err := nilClient.Backfill(context.Background(), time.Hour, 5); n != 0 || err != nil {
		t.Fatalf("nil-клиент: n=%d err=%v", n, err)
	}

	c := &Client{}
	if n, err := c.Backfill(context.Background(), time.Hour, 0); n != 0 || err != nil {
		t.Fatalf("нулевой лимит: n=%d err=%v", n, err)
	}
	if n, err := c.Backfill(context.Background(), time.Hour, 5); n != 0 || err != nil {
		t.Fatalf("без загрузчика и базы: n=%d err=%v", n, err)
	}
}

// Режим задания выбирается по классу: номер спрашивают только у кадров
// с машиной. На кадре с человеком вопрос о номере — приглашение его
// выдумать, а поиск по архиву потом находит чужое событие.
func TestCaptionModeFor(t *testing.T) {
	vehicle := []string{"car", "truck", "bus", "motorcycle", "plate"}
	for _, class := range vehicle {
		if got := captionModeFor(class, nil); got != llm.CaptionModeAll {
			t.Errorf("класс %q: режим %v, ожидался «всё» (с номерами)", class, got)
		}
	}
	other := []string{"person", "dog", "face", "external", ""}
	for _, class := range other {
		if got := captionModeFor(class, nil); got != llm.CaptionModeDescribe {
			t.Errorf("класс %q: режим %v, ожидался «описание»", class, got)
		}
	}
	// Признаки машины (марка, цвет, скорость) важнее класса: с ними
	// задание всегда полное.
	facts := []string{"признаки машины, определённые по номеру:", "цвет кузова: белый"}
	if got := captionModeFor("person", facts); got != llm.CaptionModeAll {
		t.Errorf("с признаками режим %v, ожидался «всё»", got)
	}
}

// Сохранение номера без базы и без номеров не должно падать: подпись
// считается в фоне, и ошибка записи не имеет права уронить очередь.
func TestSavePlatesWithoutDb(t *testing.T) {
	var nilClient *Client
	nilClient.savePlates(uuid.New(), []string{"A123BC77"})

	client := &Client{}
	client.savePlates(uuid.New(), []string{"A123BC77"})
	client.savePlates(uuid.New(), nil)
}
