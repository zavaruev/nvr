package notify

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/domain"
)

// Сценарий выбирает каналы сам: пустой список — «как настроено» (все
// включённые каналы), явный — только перечисленные. Перепутать эти два
// случая значит либо потерять уведомление, либо отправить его лишним людям.
func TestEventWantsChannel(t *testing.T) {
	ev := Event{Channels: []string{domain.NotifyChannelTelegram, domain.NotifyChannelPush}}
	if !ev.wantsChannel("telegram") {
		t.Error("telegram выбран — должен подходить")
	}
	if !ev.wantsChannel("push") {
		t.Error("push выбран — должен подходить")
	}
	if ev.wantsChannel("max") {
		t.Error("max не выбран — не должен подходить")
	}

	// Пустой список — решение принимают обычные правила каналов.
	all := Event{}
	for _, name := range []string{"telegram", "max", "push"} {
		if !all.wantsChannel(name) {
			t.Errorf("без списка каналов %q должен подходить", name)
		}
	}
}

// Вложение из сценария главнее настроек канала: «только текст» снимает
// вложения, «снимок» и «видео» дают одно нужное вложение.
func TestApplyAttachment(t *testing.T) {
	both := Rule{SendSnapshot: true, SendClip: true}

	if r := applyAttachment(both, ""); !r.SendSnapshot || !r.SendClip {
		t.Error("пустое вложение не должно менять правило канала")
	}
	if r := applyAttachment(both, domain.NotifyAttachText); r.SendSnapshot || r.SendClip {
		t.Error("«только текст» должно снимать оба вложения")
	}
	if r := applyAttachment(both, domain.NotifyAttachSnapshot); !r.SendSnapshot || r.SendClip {
		t.Error("«снимок» должно включать снимок и выключать видео")
	}
	base := Rule{SendSnapshot: true, SendClip: false, ClipMaxMB: 30}
	r := applyAttachment(base, domain.NotifyAttachClip)
	if r.SendSnapshot || !r.SendClip {
		t.Error("«видео» должно включать клип и выключать снимок")
	}
	if r.ClipMaxMB != 30 {
		t.Errorf("предел размера клипа не должен меняться: %d", r.ClipMaxMB)
	}

	// «Звук фразы»: у события речи нет снимка, а видео сценарий не просил.
	audio := applyAttachment(Rule{SendSnapshot: true, SendClip: true}, domain.NotifyAttachAudio)
	if audio.SendSnapshot || audio.SendClip {
		t.Error("«звук фразы» не должен тащить за собой снимок и видео канала")
	}
}

// Сценарий выбрал канал явно: его уведомление уходит в этот канал, даже
// если тип события выключен в фильтрах канала. Иначе сценарий «пришла
// Катя — написать в MAX» молча терялся бы из-за галочки в настройках MAX.
func TestScenarioChannelsBypassChannelFilters(t *testing.T) {
	restore := stubMaxAPI(t)
	defer restore()

	cfg := domain.NotificationSettings{
		Max: domain.MaxConfig{
			BotToken: "токен",
			ChatID:   "-100",
			CommonChannelConfig: domain.CommonChannelConfig{
				Enabled: true,
				Events:  []string{"audio"}, // событие «face» каналу не подходит
			},
		},
	}

	logger := &stubLogger{}
	svc := NewService(&stubSettings{cfg: cfg}, stubFiles{}, logger)

	svc.send(context.Background(), Event{
		Type:       string(domain.TriggerFace),
		CameraID:   uuid.New(),
		CameraName: "Ворота",
		Detail:     "Катя у ворот",
		Time:       time.Now(),
		Channels:   []string{domain.NotifyChannelMax},
	})

	if !logger.sentTo("max") {
		t.Errorf("явно выбранный канал не получил уведомление сценария; журнал: %v %v",
			logger.channels, logger.statuses)
	}
}

// Канал не выбран сценарием — уведомление туда не идёт, даже если канал
// включён и его правила событие пропускают.
func TestScenarioChannelsSkipUnselectedChannel(t *testing.T) {
	restore := stubMaxAPI(t)
	defer restore()

	cfg := domain.NotificationSettings{
		Max: domain.MaxConfig{
			BotToken: "токен",
			ChatID:   "-100",
			CommonChannelConfig: domain.CommonChannelConfig{
				Enabled: true,
				Events:  []string{"object"},
			},
		},
	}

	logger := &stubLogger{}
	svc := NewService(&stubSettings{cfg: cfg}, stubFiles{}, logger)

	svc.send(context.Background(), Event{
		Type:       "object",
		CameraID:   uuid.New(),
		CameraName: "Ворота",
		Detail:     "человек",
		Time:       time.Now(),
		Channels:   []string{domain.NotifyChannelTelegram},
	})

	if logger.sentTo("max") {
		t.Errorf("уведомление ушло в MAX, хотя сценарий выбрал только Telegram; журнал: %v %v",
			logger.channels, logger.statuses)
	}
}
