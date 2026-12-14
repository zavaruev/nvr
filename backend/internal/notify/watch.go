package notify

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/domain"
)

// WatchAlert — адресное уведомление по задаче наблюдения.
//
// Отличается от Event принципиально: получатель задан явно (чат или
// устройство), а не берётся из общих настроек канала. «Сообщи мне» должно
// прийти тому, кто попросил, а не всему объекту.
//
// Поэтому это отдельный путь мимо Rule: глобальные фильтры канала
// (типы событий, камеры, тихие часы) иначе молча съели бы задачу, и
// человек не понял бы, почему подписка не сработала.
type WatchAlert struct {
	// Channel — telegram. Другие каналы появятся отдельно; неизвестный
	// канал честно вернёт ошибку, а не «отправится в никуда».
	Channel string
	// Target — chat_id получателя.
	Target string
	// Title — как человек назвал задачу.
	Title string

	EventID      uuid.UUID
	CameraID     uuid.UUID
	CameraName   string
	EventType    string
	Detail       string
	MatchedName  string
	Time         time.Time
	Snapshot     []byte
	SendSnapshot bool
	// ClipPath — путь к готовому клипу события. Пустой означает «видео
	// нет или оно ещё не готово»: тогда уходит снимок.
	ClipPath string
	// Suppressed — сколько похожих совпадений не отправлено из-за задержки
	// повторов. Показываем числом: «ещё 5» честнее, чем молчать.
	Suppressed int
	// Text — свой текст задачи с уже подставленными значениями события и
	// без разметки мессенджера. Пусто — собираем автоматически по типу
	// события, как раньше. Разметку добавляет каждый канал сам: Telegram
	// понимает HTML, у MAX и push разметки нет.
	Text string
}

// pendingWatchAlert — адресное уведомление, ждущее клип.
type pendingWatchAlert struct {
	alert   WatchAlert
	expires time.Time
}

// watchPendingKey — ключ ожидания клипа.
//
// Камера и время события: менеджер записи отдаёт то же время, что пришло
// в событии, и одного этого достаточно, чтобы найти ожидание.
func watchPendingKey(a WatchAlert) string {
	return a.CameraID.String() + "|" + a.Time.Format(time.RFC3339Nano)
}

// SendWatchMax доставляет задачу наблюдения в мессенджер MAX.
//
// Адресат берётся из общих настроек уведомлений, а не из задачи: у MAX в
// системе один настроенный чат, и личного адресата у задачи нет. Если
// когда-нибудь появится несколько чатов, адрес придёт в Task.Target — поле
// уже есть, менять схему не придётся.
//
// Вложения отправляем как в Telegram: клип информативнее снимка, а два
// сообщения об одном событии человек воспринимает как сбой.
func (s *Service) SendWatchMax(ctx context.Context, a WatchAlert) error {
	settings, err := s.settings.GetServerSettings(ctx)
	if err != nil {
		return fmt.Errorf("не удалось прочитать настройки уведомлений: %w", err)
	}
	mx := settings.Notifications.Max
	if !mx.Enabled {
		return fmt.Errorf("MAX выключен в настройках уведомлений")
	}
	if strings.TrimSpace(mx.BotToken) == "" {
		return fmt.Errorf("не задан токен бота MAX")
	}
	if strings.TrimSpace(mx.ChatID) == "" {
		return fmt.Errorf("не задан чат MAX в настройках уведомлений")
	}
	if s.max == nil {
		s.max = NewMax()
	}

	// Текст для MAX без разметки: тегов он не понимает, и HTML-строки
	// пришли бы в чат как есть.
	text := watchPlainText(a)

	if clip := s.readWatchClip(ctx, a.ClipPath, mx.ClipMaxMB); len(clip) > 0 {
		if err := s.max.SendVideo(ctx, mx.BotToken, mx.ChatID, clip, text); err == nil {
			return nil
		}
		name := fmt.Sprintf("%s_%s.mp4", a.CameraName, a.Time.Format("2006-01-02_15-04-05"))
		if err := s.max.SendFile(ctx, mx.BotToken, mx.ChatID, clip, name, text); err == nil {
			return nil
		}
	}
	if a.SendSnapshot && len(a.Snapshot) > 0 {
		if err := s.max.SendImage(ctx, mx.BotToken, mx.ChatID, a.Snapshot, text); err == nil {
			return nil
		}
	}
	return s.max.SendMessage(ctx, mx.BotToken, mx.ChatID, text)
}

// watchPlainText собирает текст уведомления без разметки.
func watchPlainText(a WatchAlert) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Наблюдение: %s\n\n", strings.TrimSpace(a.Title))
	if text := strings.TrimSpace(a.Text); text != "" {
		b.WriteString(text)
		b.WriteString("\n")
	} else {
		detail := strings.TrimSpace(a.Detail)
		name := strings.TrimSpace(a.MatchedName)
		if detail != "" {
			fmt.Fprintf(&b, "%s\n", detail)
		}
		if name != "" && !strings.EqualFold(name, detail) {
			fmt.Fprintf(&b, "Человек: %s\n", name)
		}
	}
	// Ведущий пробел перед камерой убираем: имя камеры может быть пустым,
	// и строка «Камера: ,» в сообщении выглядит как ошибка.
	if camera := strings.TrimSpace(a.CameraName); camera != "" {
		fmt.Fprintf(&b, "Камера: %s\n", camera)
	}
	fmt.Fprintf(&b, "Время: %s", a.Time.Format("02.01.2006 15:04:05"))
	if a.Suppressed > 0 {
		fmt.Fprintf(&b, "\nЕщё %d похожих событий.", a.Suppressed)
	}
	return b.String()
}

// SendWatchAlert доставляет уведомление по задаче наблюдения.
//
// Синхронный вызов: вызывающий сам решает, в горутине его запускать или
// нет. Так ошибку доставки можно записать в журнал рядом с задачей.
func (s *Service) SendWatchAlert(ctx context.Context, a WatchAlert) error {
	if a.Channel != "" && a.Channel != "telegram" {
		return fmt.Errorf("канал %q пока не поддерживается", a.Channel)
	}

	settings, err := s.settings.GetServerSettings(ctx)
	if err != nil {
		return fmt.Errorf("не удалось прочитать настройки уведомлений: %w", err)
	}

	tg := settings.Notifications.Telegram
	if !tg.Enabled {
		return fmt.Errorf("Telegram выключен в настройках уведомлений")
	}
	if strings.TrimSpace(tg.BotToken) == "" {
		return fmt.Errorf("не задан токен Telegram-бота")
	}
	// Адресат задачи, заведённой в браузере, — чат из настроек: личного
	// chat_id у такой задачи нет. Задачи из бота приходят со своим чатом.
	target := strings.TrimSpace(a.Target)
	if target == "" {
		target = strings.TrimSpace(tg.ChatID)
	}
	if target == "" {
		return fmt.Errorf("не задан получатель: нет ни адресата задачи, ни чата в настройках")
	}

	client, err := s.client(tg.Transport, tg.ProxyURL)
	if err != nil {
		return err
	}

	// Ссылку строим из того же события, что и обычные тревоги: страница
	// архива одна, и параметры у неё те же.
	ev := Event{
		Type:       a.EventType,
		CameraID:   a.CameraID,
		CameraName: a.CameraName,
		Detail:     a.Detail,
		Time:       a.Time,
	}
	archiveURL := s.archiveLink(ev)
	text := buildWatchMessage(a, archiveURL)

	var button *LinkButton
	if archiveURL != "" {
		button = &LinkButton{Text: "Открыть в архиве", URL: archiveURL}
	}

	// Клип — самое информативное вложение, поэтому при его наличии
	// отправляем видео, а снимок пропускаем: два сообщения об одном
	// событии подряд человек воспринимает как сбой.
	if clip := s.readWatchClip(ctx, a.ClipPath, tg.ClipMaxMB); len(clip) > 0 {
		name := fmt.Sprintf("%s_%s.mp4", a.CameraName, a.Time.Format("2006-01-02_15-04-05"))
		if err := client.SendVideoWithButton(ctx, tg.BotToken, target, clip, text, button); err == nil {
			return nil
		}
		// Telegram ограничивает видео строже, чем документы, поэтому при
		// отказе пробуем файлом.
		if err := client.SendDocument(ctx, tg.BotToken, target, clip, name, text); err == nil {
			return nil
		}
	}

	if a.SendSnapshot && len(a.Snapshot) > 0 {
		// Снимок информативнее текста, поэтому первым; при отказе вложения
		// сообщение всё равно уйдёт текстом, а не потеряется.
		if err := client.SendPhotoWithButton(ctx, tg.BotToken, target, a.Snapshot, text, button); err == nil {
			return nil
		}
	}
	return client.SendMessageWithButton(ctx, tg.BotToken, target, text, button)
}

// NotifyWatchClipWait ставит уведомление задачи в ожидание клипа.
//
// Снимок при этом уже отправлен: человек узнаёт о событии сразу, а запись
// приходит вторым сообщением, когда её соберёт менеджер записи. Так ожидание
// не задерживает тревогу, а отсутствие записи (камера без пребуфера) не
// оставляет человека без уведомления вовсе.
func (s *Service) NotifyWatchClipWait(ctx context.Context, a WatchAlert) {
	if strings.TrimSpace(a.ClipPath) != "" || a.CameraID == uuid.Nil || a.Channel != "telegram" {
		return
	}

	key := watchPendingKey(a)
	s.pendingMu.Lock()
	if s.pendingWatch == nil {
		s.pendingWatch = make(map[string]pendingWatchAlert)
	}
	s.pendingWatch[key] = pendingWatchAlert{alert: a, expires: time.Now().Add(clipWaitTimeout)}
	s.pendingMu.Unlock()

	// Если клип не появится, запись просто убираем: повторно уведомлять
	// не о чем, снимок уже доставлен.
	go func() {
		time.Sleep(clipWaitTimeout)
		s.pendingMu.Lock()
		if p, ok := s.pendingWatch[key]; ok && time.Now().After(p.expires) {
			delete(s.pendingWatch, key)
		}
		s.pendingMu.Unlock()
	}()
}

// readWatchClip читает клип из хранилища с учётом предела размера.
//
// Предел берём из настроек Telegram: слишком большой файл мессенджер
// отвергнет целиком, и сообщение останется без видео. Лучше отправить
// снимок и ссылку, чем ничего.
func (s *Service) readWatchClip(ctx context.Context, path string, limitMB int) []byte {
	if strings.TrimSpace(path) == "" || s.files == nil {
		return nil
	}
	data, size, err := s.files.ReadStoredFile(ctx, path)
	if err != nil {
		log.Warn().Err(err).Msg("watch: не удалось прочитать клип")
		return nil
	}
	if limitMB <= 0 {
		limitMB = 45
	}
	if int(size>>20) > limitMB {
		log.Warn().Int64("bytes", size).Int("limit_mb", limitMB).
			Msg("watch: клип больше предела, отправляю без видео")
		return nil
	}
	return data
}

// userDevices — источник устройств конкретного пользователя.
//
// Интерфейс объявлен здесь, а не в PushDevices: общая рассылка (ForSending)
// и адресная (ByUser) — разные задачи, и не каждый источник устройств
// обязан уметь обе. В основной сборке это PushTokenRepo.
type userDevices interface {
	ByUser(ctx context.Context, userID uuid.UUID) ([]domain.PushToken, error)
}

// SendWatchPush доставляет задачу наблюдения в мобильное приложение.
//
// Адресат — конкретный пользователь: push уходит только на его устройства,
// а не на все телефоны объекта. Это отличие от общих тревог, где
// получателей выбирают настройки канала.
func (s *Service) SendWatchPush(ctx context.Context, a WatchAlert, userID uuid.UUID) error {
	if userID == uuid.Nil {
		return fmt.Errorf("не задан получатель задачи")
	}
	if s.fcm == nil {
		return fmt.Errorf("push-уведомления не настроены")
	}
	devices, ok := s.devices.(userDevices)
	if !ok {
		return fmt.Errorf("хранилище устройств не поддерживает адресную отправку")
	}

	tokens, err := devices.ByUser(ctx, userID)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("у пользователя нет зарегистрированных устройств")
	}

	msg := PushMessage{
		Title: "Наблюдение: " + a.Title,
		Body:  watchPushBody(a),
		Data: map[string]string{
			"type":      "watch_task",
			"event_id":  a.EventID.String(),
			"camera_id": a.CameraID.String(),
		},
	}

	var gone []string
	sent := 0
	for _, t := range tokens {
		if err := s.fcm.Send(ctx, t.Token, msg); err != nil {
			if errors.Is(err, ErrTokenGone) {
				gone = append(gone, t.Token)
				continue
			}
			log.Warn().Err(err).Msg("не удалось отправить задачу наблюдения в приложение")
			continue
		}
		sent++
	}
	if len(gone) > 0 {
		// Мёртвые токены убираем сразу: иначе они копятся и тормозят
		// каждую следующую отправку.
		_ = s.devices.DeleteMany(ctx, gone)
	}
	if sent == 0 {
		return fmt.Errorf("ни одно устройство не приняло уведомление")
	}
	return nil
}

// watchPushBody собирает короткий текст для push.
func watchPushBody(a WatchAlert) string {
	parts := make([]string, 0, 3)
	// Свой текст задачи важнее автоматического: человек писал его для
	// себя, и заменять его разбором события — значит спорить с автором.
	if text := strings.TrimSpace(a.Text); text != "" {
		parts = append(parts, text)
	} else {
		if detail := strings.TrimSpace(a.Detail); detail != "" {
			parts = append(parts, detail)
		}
		if name := strings.TrimSpace(a.MatchedName); name != "" && !strings.EqualFold(name, a.Detail) {
			parts = append(parts, name)
		}
	}
	if camera := strings.TrimSpace(a.CameraName); camera != "" {
		parts = append(parts, camera)
	}
	parts = append(parts, a.Time.Format("02.01 15:04"))
	body := strings.Join(parts, " · ")
	if a.Suppressed > 0 {
		body += fmt.Sprintf(" · ещё %d", a.Suppressed)
	}
	return body
}

// buildWatchMessage собирает текст уведомления по задаче.
func buildWatchMessage(a WatchAlert, archiveURL string) string {
	var b strings.Builder

	// Заголовок — название задачи: по нему человек сразу вспоминает,
	// что сам просил, а не гадает, почему пришло сообщение.
	b.WriteString("<b>Наблюдение: ")
	b.WriteString(html.EscapeString(strings.TrimSpace(a.Title)))
	b.WriteString("</b>\n\n")

	// Свой текст задачи заменяет автоматический разбор события целиком:
	// человек, написавший «Катя во дворе, сама открыла калитку», не ждёт
	// рядом ещё и «Обнаружен объект / Детали: person». Служебные строки
	// (камера, время) остаются — они нужны для проверки.
	if text := strings.TrimSpace(a.Text); text != "" {
		b.WriteString(html.EscapeString(text))
		b.WriteString("\n")
	} else {
		switch a.EventType {
		case "plate":
			b.WriteString("Распознан номер\n")
		case "face":
			b.WriteString("Распознано лицо\n")
		case "line":
			b.WriteString("Пересечена линия\n")
		default:
			b.WriteString("Обнаружен объект\n")
		}
	}

	b.WriteString("Камера: <b>")
	b.WriteString(html.EscapeString(a.CameraName))
	b.WriteString("</b>\n")

	detail := strings.TrimSpace(a.Detail)
	name := strings.TrimSpace(a.MatchedName)
	if strings.TrimSpace(a.Text) == "" {
		switch {
		case detail != "" && name != "" && !strings.EqualFold(detail, name):
			b.WriteString("Событие: ")
			b.WriteString(html.EscapeString(detail))
			b.WriteString("\nЧеловек: <b>")
			b.WriteString(html.EscapeString(name))
			b.WriteString("</b>\n")
		case detail != "":
			b.WriteString("Детали: <b>")
			b.WriteString(html.EscapeString(detail))
			b.WriteString("</b>\n")
		case name != "":
			b.WriteString("Человек: <b>")
			b.WriteString(html.EscapeString(name))
			b.WriteString("</b>\n")
		}
	}

	b.WriteString("Время: ")
	b.WriteString(a.Time.Format("02.01.2006 15:04:05"))

	if a.Suppressed > 0 {
		fmt.Fprintf(&b, "\nЕщё %d похожих событий — не показываю каждое, чтобы не заваливать.", a.Suppressed)
	}

	if archiveURL != "" {
		b.WriteString("\n\n<a href=\"")
		b.WriteString(html.EscapeString(archiveURL))
		b.WriteString("\">Открыть в архиве</a>")
	}

	return b.String()
}
