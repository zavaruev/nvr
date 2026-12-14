package main

import (
	"context"

	"github.com/google/uuid"

	natspkg "github.com/nvr/backend/internal/nats"
	"github.com/nvr/backend/internal/notify"
	"github.com/nvr/backend/internal/watcher"
	"github.com/rs/zerolog/log"
)

// watchAdapter переводит событие из пакета NATS в признаки для наблюдений.
//
// Отдельный адаптер нужен, чтобы пакеты nats и watcher не знали друг о
// друге: подписчик описывает событие своими типами, сервис наблюдений —
// своими, а перевод живёт рядом с точкой сборки.
type watchAdapter struct {
	svc *watcher.Service
}

// Observe передаёт событие в сервис наблюдений.
func (a watchAdapter) Observe(ctx context.Context, ev natspkg.WatchEvent) {
	if a.svc == nil {
		return
	}

	triggers := make([]watcher.Trigger, 0, len(ev.Triggers))
	for _, tr := range ev.Triggers {
		triggers = append(triggers, watcher.Trigger{Type: tr.Type, Detail: tr.Detail})
	}

	a.svc.Observe(ctx, watcher.Features{
		EventID:        ev.EventID,
		CameraID:       ev.CameraID,
		CameraName:     ev.CameraName,
		ObjectClass:    ev.ObjectClass,
		Color:          ev.Color,
		Kind:           ev.Kind,
		TriggerType:    ev.TriggerType,
		TriggerDetail:  ev.TriggerDetail,
		MatchedName:    ev.MatchedName,
		MatchedID:      ev.MatchedID,
		MatchType:      ev.MatchType,
		PlateText:      ev.PlateText,
		Triggers:       triggers,
		Embedding:      ev.Embedding,
		EmbeddingModel: ev.EmbeddingModel,
		Time:           ev.Time,
		Snapshot:       ev.Snapshot,
	})
}

// watchDeliverer доставляет совпадение адресату задачи.
type watchDeliverer struct {
	notifier *notify.Service
}

// DeliverWatch отправляет адресное уведомление.
//
// Одна задача может требовать несколько каналов: человек хочет и в
// телеграм, и в приложение сразу. Каналы различаются получателем: у
// Telegram это чат, у приложения — пользователь, у MAX — чат из общих
// настроек уведомлений (личного адресата у MAX в системе нет).
// Неудача одного канала не отменяет остальные: «в телеграм не ушло» не
// повод молчать в приложении.
func (d watchDeliverer) DeliverWatch(ctx context.Context, hit watcher.Hit) {
	if d.notifier == nil {
		return
	}

	channels := watcher.ChannelsFor(hit.Task)
	if len(channels) == 0 {
		log.Warn().Str("task", hit.Task.ID.String()).
			Msg("watch: у задачи не задан ни один канал доставки")
		return
	}

	alert := notify.WatchAlert{
		Channel:      hit.Task.Channel,
		Target:       hit.Task.Target,
		Title:        hit.Task.Title,
		EventID:      hit.EventID,
		CameraID:     hit.CameraID,
		CameraName:   hit.CameraName,
		EventType:    hit.EventType,
		Detail:       hit.Detail,
		MatchedName:  hit.MatchedName,
		Time:         hit.Time,
		Snapshot:     hit.Snapshot,
		SendSnapshot: hit.SendSnapshot,
		Suppressed:   hit.SuppressedCount,
		Text:         hit.Task.MessageText,
	}

	for _, channel := range channels {
		// Озвучка на динамике камеры доставляется не здесь: она звучит в
		// момент сопоставления задачи (см. watcher.Observe), где известно
		// событие и камера. Здесь её только пропускаем, иначе на канал
		// «tts» улетело бы сообщение в мессенджер.
		if channel == "tts" {
			continue
		}
		alert.Channel = channel
		var err error
		switch channel {
		case "push":
			// В приложении адресат — пользователь, а не чат.
			userID, parseErr := uuid.Parse(hit.Task.Target)
			if parseErr != nil {
				err = parseErr
			} else {
				err = d.notifier.SendWatchPush(ctx, alert, userID)
			}
		case "max":
			// Адресат MAX берётся из общих настроек уведомлений: личного
			// чата у задачи нет, и придумывать его в форме нечего.
			err = d.notifier.SendWatchMax(ctx, alert)
		default:
			err = d.notifier.SendWatchAlert(ctx, alert)
		}

		// Снимок уже доставлен; если задача просит видео, ждём клип
		// отдельным сообщением. Ожидание не задерживает саму тревогу.
		if err == nil && hit.Task.SendClip && channel != "push" {
			d.notifier.NotifyWatchClipWait(ctx, alert)
		}

		if err != nil {
			// Ошибка доставки не должна ломать поток событий: задача
			// остаётся активной, и следующее событие будет новой попыткой.
			log.Warn().Err(err).Str("task", hit.Task.ID.String()).
				Str("channel", channel).
				Msg("watch: уведомление не доставлено")
		}
	}
}
