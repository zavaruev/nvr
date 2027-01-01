package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/notify"
)

// Условие «конкретное лицо» из справочника. Событие без опознанной записи
// условие не выполняет: иначе «пришёл Иван — открыть дверь» срабатывал бы
// на кого угодно.
func TestRuleMatchesFaceIDs(t *testing.T) {
	e := acsTestEngine(t)
	ivan := uuid.New()
	other := uuid.New()

	rule := domain.SecurityRule{
		Source:        "detection",
		ObjectClasses: []string{"face"},
		MatchTypes:    []string{"known"},
		FaceIDs:       []uuid.UUID{ivan},
	}
	if !e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "face", MatchType: "known", MatchedID: ivan,
	}) {
		t.Error("лицо из условия должно подходить")
	}
	if e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "face", MatchType: "known", MatchedID: other,
	}) {
		t.Error("другое лицо не должно подходить")
	}
	if e.ruleMatchesBool(rule, ruleEvent{ObjectClass: "face", MatchType: "unknown"}) {
		t.Error("неопознанное лицо не должно подходить")
	}

	// Пустой список — условие не задано.
	any := domain.SecurityRule{Source: "detection", ObjectClasses: []string{"face"}}
	if !e.ruleMatchesBool(any, ruleEvent{ObjectClass: "face", MatchType: "unknown"}) {
		t.Error("без условия по лицам неопознанное лицо должно подходить")
	}
}

// Условие «пользователь» теперь работает и для лиц: лицо может быть
// привязано к учётной записи, как номер.
func TestRuleMatchesFaceUser(t *testing.T) {
	e := acsTestEngine(t)
	katya := uuid.New()
	face := uuid.New()

	rule := domain.SecurityRule{Source: "detection", UserIDs: []uuid.UUID{katya}}
	if !e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "face", MatchType: "known", MatchedID: face, MatchedUserID: &katya,
	}) {
		t.Error("лицо пользователя должно подходить под условие по пользователю")
	}
	if e.ruleMatchesBool(rule, ruleEvent{
		ObjectClass: "face", MatchType: "known", MatchedID: face,
	}) {
		t.Error("лицо без привязки к пользователю не должно подходить")
	}
}

// Настройки уведомления сценария: каналы и вложение — закрытые списки,
// опечатка должна быть ошибкой сохранения, а не молчаливым «не отправлять».
func TestNormalizeNotifyAction(t *testing.T) {
	a := &domain.SecurityNotifyAction{
		Detail:     "  {name} у ворот  ",
		Channels:   []string{" Telegram ", "max", "telegram", ""},
		Attachment: " Clip ",
	}
	if err := normalizeNotifyAction(a); err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if len(a.Channels) != 2 || a.Channels[0] != domain.NotifyChannelTelegram ||
		a.Channels[1] != domain.NotifyChannelMax {
		t.Errorf("каналы не нормализованы: %v", a.Channels)
	}
	if a.Attachment != domain.NotifyAttachClip {
		t.Errorf("вложение = %q, ожидалось clip", a.Attachment)
	}
	if a.Detail != "{name} у ворот" {
		t.Errorf("текст не обрезан: %q", a.Detail)
	}

	if err := normalizeNotifyAction(&domain.SecurityNotifyAction{Channels: []string{"viber"}}); err == nil {
		t.Error("неизвестный канал должен быть ошибкой")
	}
	if err := normalizeNotifyAction(&domain.SecurityNotifyAction{Attachment: "video"}); err == nil {
		t.Error("неизвестное вложение должно быть ошибкой")
	}
	if err := normalizeNotifyAction(nil); err != nil {
		t.Errorf("пустые настройки — не ошибка: %v", err)
	}
}

// notifyCapture — подставной получатель уведомлений сценария.
type notifyCapture struct {
	events []notify.Event
}

func (n *notifyCapture) Notify(_ context.Context, ev notify.Event) {
	n.events = append(n.events, ev)
}

// Уведомление сценария: подстановки в тексте и выбранные каналы с вложением
// доезжают до сервиса уведомлений, а пустые настройки дают прежнее
// поведение («по настройкам каналов»).
func TestApplyNotifyTemplateChannelsAttachment(t *testing.T) {
	eng := acsTestEngine(t)
	cap := &notifyCapture{}
	eng.notifier = cap

	katya := uuid.New()
	rule := domain.SecurityRule{
		ID:   uuid.New(),
		Name: "Катя у ворот",
		Actions: domain.SecurityActions{
			Notify: &domain.SecurityNotifyAction{
				Detail:     "{name|гость} у ворот в {time} ({user})",
				Channels:   []string{domain.NotifyChannelTelegram, domain.NotifyChannelPush},
				Attachment: domain.NotifyAttachClip,
			},
		},
	}
	eng.apply(context.Background(), rule, ruleEvent{
		CameraName:      "Ворота",
		ObjectClass:     "face",
		MatchType:       "known",
		TriggerType:     "face",
		TriggerDetail:   "катя",
		MatchedName:     "катя",
		MatchedUserID:   &katya,
		MatchedUserName: "katya",
		Time:            time.Date(2026, 12, 30, 8, 15, 0, 0, time.Local),
	})
	if len(cap.events) != 1 {
		t.Fatalf("уведомлений %d, ожидалось одно", len(cap.events))
	}
	ev := cap.events[0]
	if !strings.Contains(ev.Detail, "катя у ворот в 08:15 (katya)") {
		t.Errorf("подстановки не сработали: %q", ev.Detail)
	}
	if len(ev.Channels) != 2 || ev.Channels[0] != domain.NotifyChannelTelegram ||
		ev.Channels[1] != domain.NotifyChannelPush {
		t.Errorf("каналы не переданы: %v", ev.Channels)
	}
	if ev.Attachment != domain.NotifyAttachClip {
		t.Errorf("вложение = %q, ожидалось clip", ev.Attachment)
	}

	// Без настроек — прежнее поведение: ни каналов, ни вложения.
	plain := domain.SecurityRule{
		ID:      uuid.New(),
		Name:    "Простое",
		Actions: domain.SecurityActions{Notify: &domain.SecurityNotifyAction{}},
	}
	eng.apply(context.Background(), plain, ruleEvent{
		CameraName: "Ворота", ObjectClass: "person", TriggerType: "object",
		TriggerDetail: "person", Time: time.Now(),
	})
	if len(cap.events) != 2 {
		t.Fatalf("ожидалось второе уведомление, получено %d", len(cap.events))
	}
	if len(cap.events[1].Channels) != 0 || cap.events[1].Attachment != "" {
		t.Errorf("пустые настройки должны остаться пустыми: %+v", cap.events[1])
	}
}

// Текст уведомления сохраняет переносы строк: в мессенджере его читают
// глазами, в отличие от фразы для синтеза речи.
func TestRenderNotifyTextKeepsLines(t *testing.T) {
	got := RenderNotifyText("{name} у ворот\nКамера: {camera}", map[string]string{
		"name": "катя", "camera": "Ворота",
	})
	if got != "катя у ворот\nКамера: Ворота" {
		t.Errorf("переносы строк не сохранены: %q", got)
	}
	speak := RenderSpeakText("{name} у ворот\nКамера: {camera}", map[string]string{
		"name": "катя", "camera": "Ворота",
	})
	if strings.Contains(speak, "\n") {
		t.Errorf("для речи переносы должны склеиваться: %q", speak)
	}
	if got := RenderNotifyText("Пришёл {name|гость}", map[string]string{"name": ""}); got != "Пришёл гость" {
		t.Errorf("запасное слово не сработало: %q", got)
	}
}

// Речь с вложением «звук»: правило просит голосовое, у события речи есть
// путь к фразе — он должен доехать до уведомления. Без пути уведомление
// всё равно уходит: текст важнее вложения.
func TestNotifyAudioAttachmentForSpeech(t *testing.T) {
	eng := acsTestEngine(t)
	cap := &notifyCapture{}
	eng.notifier = cap

	rule := domain.SecurityRule{
		ID:   uuid.New(),
		Name: "Катя сказала",
		Actions: domain.SecurityActions{
			Notify: &domain.SecurityNotifyAction{Attachment: domain.NotifyAttachAudio},
		},
	}
	eng.apply(context.Background(), rule, ruleEvent{
		EventID:       uuid.New(),
		CameraName:    "кухня",
		ObjectClass:   domain.ObjectClassSpeech,
		TriggerType:   "speech",
		TriggerDetail: "иван иди спать",
		Time:          time.Now(),
	})
	if len(cap.events) != 1 {
		t.Fatalf("уведомлений %d, ожидалось одно", len(cap.events))
	}
	if cap.events[0].Attachment != domain.NotifyAttachAudio {
		t.Errorf("вложение = %q, ожидалось audio", cap.events[0].Attachment)
	}

	// Тот же сценарий, но событие не про речь: звука нет, уведомление уходит.
	eng.apply(context.Background(), rule, ruleEvent{
		CameraName: "воротa", ObjectClass: "person", TriggerType: "object",
		TriggerDetail: "person", Time: time.Now(),
	})
	if len(cap.events) != 2 {
		t.Fatalf("уведомление о человеке потерялось: %d", len(cap.events))
	}
	if cap.events[1].AudioPath != "" {
		t.Errorf("у события не речи не должно быть звука фразы: %q", cap.events[1].AudioPath)
	}
}

// Запись по сценарию речи помечается своим триггером: в кадре могло не
// быть никого, и «объекты» в архиве было бы неправдой.
func TestSpeechRuleClipTrigger(t *testing.T) {
	if got := ruleClipTrigger(domain.ObjectClassSpeech); got != domain.TriggerSpeech {
		t.Errorf("речь: триггер %q, ожидался %q", got, domain.TriggerSpeech)
	}
	if got := ruleClipTrigger("person"); got != domain.TriggerObject {
		t.Errorf("человек: триггер %q, ожидался object", got)
	}
	if got := ruleClipTrigger(domain.ObjectClassExternal); got != domain.TriggerExternal {
		t.Errorf("внешний сигнал: триггер %q, ожидался external", got)
	}
	if got := ruleClipTrigger(domain.ObjectClassACS); got != domain.TriggerACS {
		t.Errorf("СКУД: триггер %q, ожидался acs", got)
	}
}
