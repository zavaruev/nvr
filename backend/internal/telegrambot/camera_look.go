package telegrambot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/notify"
	"github.com/nvr/backend/internal/service"
)

// lookWidth — ширина кадра, которую просим у камеры для ответа в чате.
//
// 640 — та же ширина, что служба MCP отдаёт по умолчанию: в Telegram
// картинка всё равно ужимается, а зрячей модели для описания больше не
// нужно. Полный кадр 4K весит около мегабайта и приходит секундами.
const lookWidth = 640

// lookIntent — что человек просит сделать с камерой прямо сейчас.
type lookIntent struct {
	// Tool — инструмент MCP камеры: see, status, look, follow, stop.
	Tool string
	Args map[string]any
	// Hint — переспрос, когда просьба понята, но неполна: «поверни камеру»
	// без направления. Tool при этом пуст, камера не нужна.
	Hint string
}

var minutesPattern = regexp.MustCompile(`(\d{1,2})\s*мин`)

// parseLookIntent разбирает просьбу посмотреть на камеру или повернуть её.
//
// Разбор по словам, как и у медиа, и по той же причине: ответ должен быть
// предсказуемым. Отличие от «пришли видео» — просьба про настоящее время
// («сейчас», «посмотри»), поэтому у неё есть стоп-слова прошлого:
// «посмотри, что было вчера» — это поиск по архиву, а не кадр сейчас.
func parseLookIntent(question string) (lookIntent, bool) {
	q := normalized(question)
	if q == "" {
		return lookIntent{}, false
	}

	// Поворот — только по глаголу: «налево» в вопросе про машину слева во
	// дворе не означает «поверни налево».
	if hasAny(q, "поверни", "повернуть", "повернись", "крути", "направь", "наведи") {
		dir := lookDirection(q)
		if dir == "" {
			return lookIntent{Hint: "Куда повернуть? Скажите «налево», «направо», «вверх» или «вниз»."}, true
		}
		return lookIntent{
			Tool: service.CameraMCPToolLook,
			Args: map[string]any{"direction": dir},
		}, true
	}

	if hasAny(q, "следи", "следить", "проследи") {
		what := followTarget(q)
		if what == "" {
			// «Следи за…» без объекта: камера сама не угадает, за кем, а
			// слежение за случайным объектом хуже уточняющего вопроса.
			return lookIntent{Hint: "За кем следить? Скажите «следи за машиной», «за человеком» или «за животным»."}, true
		}
		args := map[string]any{"what": what}
		if m := minutesPattern.FindStringSubmatch(q); len(m) == 2 {
			if n, err := strconv.ParseFloat(m[1], 64); err == nil && n >= 1 && n <= 60 {
				args["minutes"] = n
			}
		}
		return lookIntent{Tool: service.CameraMCPToolFollow, Args: args}, true
	}

	if hasAny(q, "останови", "остановить", "хватит") &&
		hasAny(q, "камер", "поворот", "крут", "слеж", "ptz", "голов") {
		return lookIntent{Tool: service.CameraMCPToolStop, Args: map[string]any{}}, true
	}

	if hasAny(q, "поворачивается", "крутится", "вращается", "вертится", "ptz",
		"что умеет камера", "какие инструменты", "состояние камеры", "статус камеры") {
		return lookIntent{Tool: service.CameraMCPToolStatus, Args: map[string]any{}}, true
	}

	// Стоп-слова прошлого: «посмотри, что было у калитки» — вопрос архиву.
	if hasAny(q, "было", "был", "была", "были", "вчера", "недел", "утро", "утром",
		"вечер", "ноч", "запис", "видео", "клип", "архив", "найди") {
		return lookIntent{}, false
	}

	if hasAny(q, "что сейчас", "сейчас что", "сейчас на", "что видно", "что видишь",
		"что видит", "посмотри", "глянь", "есть ли кто", "кто там", "что там",
		"что на камере", "проверь камеру", "покажи сейчас") {
		return lookIntent{
			Tool: service.CameraMCPToolSee,
			Args: map[string]any{"width": lookWidth},
		}, true
	}
	return lookIntent{}, false
}

// lookDirection берёт направление поворота из фразы.
func lookDirection(q string) string {
	switch {
	case hasAny(q, "налево", "влево", "левее"):
		return "left"
	case hasAny(q, "направо", "вправо", "правее"):
		return "right"
	case hasAny(q, "вверх", "выше"):
		return "up"
	case hasAny(q, "вниз", "ниже"):
		return "down"
	}
	return ""
}

// followTarget — за кем следить, в терминах камеры.
func followTarget(q string) string {
	switch {
	case hasAny(q, "машин", "авто", "транспорт"):
		return "vehicle"
	case hasAny(q, "животн", "кошк", "собак", "кота", "пса"):
		return "animal"
	case hasAny(q, "человек", "люд", "людьми", "прохож", "пешеход"):
		return "human"
	}
	return ""
}

// lookResult — исход просьбы «посмотри на камеру».
//
// Форма та же, что у mediaResult: Handled=false оставляет вопрос обычному
// пути (сводка, архив, модель), Message — ответ без кадра, Payload — кадр
// с подписью.
type lookResult struct {
	Handled bool
	Payload *mediaPayload
	Message string
}

// lookScoped снимает кадр камерой сейчас (MCP see), поворачивает её или
// спрашивает, что она умеет.
//
// cameraID — область вопроса из карточки камеры: там называть камеру
// словами не нужно. visible — круг видимых пользователю камер: в чате
// приложения камеру, названную словами, выбираем только среди них, потому
// что живой кадр приходит в ответе, и проверить его потом некому.
func (b *Bot) lookScoped(ctx context.Context, question string, cameraID uuid.UUID, visible *CameraVisible) lookResult {
	if b.cameraMCP == nil {
		return lookResult{}
	}

	intent, ok := parseLookIntent(question)
	if !ok {
		return lookResult{}
	}
	if intent.Hint != "" {
		return lookResult{Handled: true, Message: intent.Hint}
	}

	cameras, err := b.store.Cameras(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Помощник: не удалось прочитать камеры для взгляда")
		return lookResult{}
	}
	if visible != nil && !visible.All {
		// Чужая камера не должна ни совпасть по названию, ни мелькнуть в
		// подсказке со списком: человеку показываем только его камеры.
		filtered := make([]Camera, 0, len(cameras))
		for _, c := range cameras {
			if visible.allows(c.ID) {
				filtered = append(filtered, c)
			}
		}
		cameras = filtered
	}
	cam := matchCamera(question, cameras)
	if cam == nil && cameraID != uuid.Nil {
		cam = cameraByID(cameras, cameraID)
	}
	if cam == nil {
		// «Что сейчас происходит» без камеры — вопрос про систему, а не про
		// кадр: пусть отвечает сводка, а не подсказка со списком камер.
		if intent.Tool == service.CameraMCPToolSee &&
			hasAny(normalized(question), "происходит", "творится") {
			return lookResult{}
		}
		return lookResult{Handled: true, Message: b.cameraListHint(cameras)}
	}
	if !cam.Enabled {
		return lookResult{Handled: true,
			Message: fmt.Sprintf("Камера «%s» выключена — показать её сейчас нельзя.", escapeKeepTags(cam.Name))}
	}

	res, err := b.cameraMCP.CallByID(ctx, cam.ID, intent.Tool, intent.Args)
	if err != nil {
		// Причину показываем словами службы: «MCP на камере не включён»,
		// «камера не ответила» — человеку это и нужно, а не «ошибка 500».
		return lookResult{Handled: true,
			Message: fmt.Sprintf("Камера «%s»: %v", escapeKeepTags(cam.Name), err)}
	}
	if res == nil {
		return lookResult{Handled: true,
			Message: fmt.Sprintf("Камера «%s» ничего не ответила.", escapeKeepTags(cam.Name))}
	}
	if res.IsError {
		return lookResult{Handled: true,
			Message: fmt.Sprintf("Камера «%s»: %s", escapeKeepTags(cam.Name),
				escapeKeepTags(service.CameraMCPErrorText(res.Text)))}
	}

	if len(res.Image) > 0 && intent.Tool != service.CameraMCPToolStatus {
		return b.frameResult(ctx, cam, res, intent.Tool)
	}
	if intent.Tool == service.CameraMCPToolStatus {
		return lookResult{Handled: true, Message: cameraStatusAnswer(cam, res.Text)}
	}
	return lookResult{Handled: true, Message: cameraToolAnswer(cam, res.Text)}
}

// frameResult собирает кадр: подпись и картинку.
func (b *Bot) frameResult(ctx context.Context, cam *Camera, res *service.CameraMCPResult, tool string) lookResult {
	now := time.Now()

	// Текст камеры рядом с кадром — сопроводительный JSON (номер вида,
	// размер картинки, найденные объекты), а не описание. Человеку нужно
	// описание, поэтому зовём зрячую модель, которая уже пишет подписи
	// событий; без неё подпись остаётся без описания — сам кадр виден, и
	// это лучше, чем JSON в подписи.
	desc := ""
	if b.captioner != nil {
		caption, err := b.captioner.CaptionImage(ctx, res.Image, b.captionModel)
		if err == nil {
			desc = strings.TrimSpace(caption)
		} else {
			log.Debug().Err(err).Str("camera", cam.Name).
				Msg("Помощник: кадр камеры не описан")
		}
	}

	header := fmt.Sprintf("<b>%s</b> · %s · сейчас",
		escapeKeepTags(cam.Name), now.Format("02.01 15:04"))
	if tool == service.CameraMCPToolLook {
		// После поворота человек ждёт подтверждения, что камера сдвинулась:
		// без пометки новый кадр выглядит как прежний.
		header += " · повернул"
	}
	parts := []string{header}
	if desc != "" {
		parts = append(parts, escapeKeepTags(desc))
	}
	return lookResult{Handled: true, Payload: &mediaPayload{
		Kind:       "photo",
		Data:       res.Image,
		Caption:    trimCaption(strings.Join(parts, "\n")),
		CameraName: cam.Name,
		When:       now,
	}}
}

// cameraStatusAnswer пересказывает ответ инструмента status словами.
//
// Камера отдаёт JSON (голова, слежение, детекция, свет), а оператору в
// чате нужен вывод: «голова не поворачивается, потому что…» — а не строка,
// которую надо разбирать глазами.
func cameraStatusAnswer(cam *Camera, text string) string {
	var st struct {
		Head struct {
			CanTurn bool   `json:"can_turn"`
			Why     string `json:"why"`
		} `json:"head"`
		ObjectDetection struct {
			State        string   `json:"state"`
			CanRecognise []string `json:"can_recognise"`
		} `json:"object_detection"`
		Follow struct {
			State string `json:"state"`
		} `json:"follow"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &st); err != nil {
		// Не JSON — камера ответила текстом, показываем как есть.
		return fmt.Sprintf("Камера «%s»: %s", escapeKeepTags(cam.Name), escapeKeepTags(text))
	}

	lines := []string{fmt.Sprintf("<b>Камера «%s»</b>", escapeKeepTags(cam.Name))}
	if st.Head.CanTurn {
		lines = append(lines, "• голова: поворачивается")
	} else {
		reason := "поворот не предусмотрен"
		if why := strings.TrimSpace(st.Head.Why); why != "" {
			reason = why
		}
		lines = append(lines, "• голова: не поворачивается — "+escapeKeepTags(reason))
	}
	if st.Follow.State == "on" {
		lines = append(lines, "• слежение: включено")
	} else if st.Follow.State != "" {
		lines = append(lines, "• слежение: выключено")
	}
	if st.ObjectDetection.State == "started" {
		line := "• детекция объектов на камере: работает"
		if len(st.ObjectDetection.CanRecognise) > 0 {
			line += " (" + strings.Join(st.ObjectDetection.CanRecognise, ", ") + ")"
		}
		lines = append(lines, line)
	} else if st.ObjectDetection.State != "" {
		lines = append(lines, "• детекция объектов на камере: выключена")
	}
	return strings.Join(lines, "\n")
}

// cameraToolAnswer озвучивает прочие инструменты камеры (слежение, стоп).
//
// Своего текста у нас для них пока нет — головы с шаговым приводом ещё не
// проверялись на живой камере (см. plans/camera-mcp-plan.md), поэтому
// честно показываем, что ответила камера, вместо выдуманного «готово».
func cameraToolAnswer(cam *Camera, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Sprintf("Камера «%s»: команда принята.", escapeKeepTags(cam.Name))
	}
	return fmt.Sprintf("Камера «%s»: %s", escapeKeepTags(cam.Name), escapeKeepTags(text))
}

// lookReply отвечает на «посмотри, что сейчас» в Telegram: кадр с подписью
// или текстовый ответ (статус, отказ, подсказка).
//
// Круг камер не ограничиваем: чат разрешён списком в настройках и видит
// парк целиком, как и остальные ответы бота.
func (b *Bot) lookReply(ctx context.Context, tg *notify.Telegram, token string, chatID int64, question string) bool {
	result := b.lookScoped(ctx, question, uuid.Nil, nil)
	if !result.Handled {
		return false
	}

	id := formatChatID(chatID)
	if result.Message != "" {
		b.send(ctx, tg, token, chatID, escapeKeepTags(result.Message))
	}
	payload := result.Payload
	if payload == nil {
		return true
	}

	_ = tg.SendChatAction(ctx, token, id, "upload_photo")
	if err := tg.SendPhoto(ctx, token, id, payload.Data, payload.Caption); err != nil {
		log.Warn().Err(err).Str("camera", payload.CameraName).
			Msg("Помощник: кадр камеры не отправился")
		return true
	}
	log.Info().Str("camera", payload.CameraName).Int("bytes", len(payload.Data)).
		Msg("Помощник: отправлен кадр камеры")
	return true
}

// payloadBase64 — кадр в base64 для чата в приложении.
//
// Байты в JSON гоняем только для живого кадра: клип архива бывает в
// десятки мегабайт и качается отдельным запросом, а кадр 640 px — около
// пятидесяти килобайт. Второй запрос за ним не нужен ещё и потому, что
// он пришёл бы уже другим кадром, а описание относится к этому.
func payloadBase64(p *mediaPayload) string {
	if p == nil || len(p.Data) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(p.Data)
}
