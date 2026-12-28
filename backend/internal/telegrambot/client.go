package telegrambot

import (
	"context"
	"errors"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/nvr/backend/internal/watcher"

	"github.com/rs/zerolog/log"
)

// Ответ для мобильного приложения.
//
// Пакет называется telegrambot исторически: сначала разговор был только в
// Telegram. Логика ответа от канала не зависит — решения «что было у
// калитки», подсчёт событий и поиск записи одинаковы и в мессенджере, и в
// приложении. Поэтому мобильный чат использует те же решения, а не их
// копию: иначе ответы в двух местах разошлись бы при первой же правке.

// ClientMedia — файл, который нужно показать в приложении.
type ClientMedia struct {
	// Kind — "video" или "photo".
	Kind string `json:"kind"`
	// Caption — подпись: камера, время и описание кадра.
	Caption string    `json:"caption"`
	Camera  string    `json:"camera"`
	When    time.Time `json:"when"`
	// RecordingID или EventID — по ним приложение качает файл отдельным
	// запросом. Байты в JSON не гоняем: клип бывает в десятки мегабайт.
	RecordingID string `json:"recording_id,omitempty"`
	EventID     string `json:"event_id,omitempty"`
	// ImageBase64 — живой кадр с камеры («посмотри, что сейчас»).
	// У него нет ни события, ни записи, а кадр нужен именно тот, который
	// описал помощник; 640 px — около пятидесяти килобайт, и лишний запрос
	// за файлом только показал бы уже другой кадр.
	ImageBase64 string `json:"image_base64,omitempty"`
}

// ClientProposal — разобранная задача наблюдения для подтверждения.
//
// Приложение показывает её карточкой и отправляет на POST /watch-tasks
// после согласия человека. Адресат (channel/target) здесь не передаётся:
// сервер подставляет владельца токена сам — иначе приложение могло бы
// подписать другого человека на свои события.
type ClientProposal struct {
	Title           string                 `json:"title"`
	SourceText      string                 `json:"source_text"`
	Summary         string                 `json:"summary"`
	DetectionKinds  []string               `json:"detection_kinds"`
	ObjectClasses   []string               `json:"object_classes"`
	Colors          []string               `json:"colors"`
	CameraIDs       []uuid.UUID            `json:"camera_ids"`
	PersonNames     []string               `json:"person_names"`
	FaceIDs         []uuid.UUID            `json:"face_ids"`
	MatchTypes      []string               `json:"match_types"`
	PlatePatterns   []watcher.PlatePattern `json:"plate_patterns"`
	CooldownMinutes int                    `json:"cooldown_minutes"`
	Once            bool                   `json:"once"`
	// ExpiresAt — когда задача перестанет действовать. Пусто — бессрочно.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// ClientAnswer — ответ на вопрос в мобильном чате.
type ClientAnswer struct {
	// Text — текст ответа. У ответа с файлом это подпись к нему.
	Text string `json:"text"`
	// Media — файл, который нужно показать.
	Media *ClientMedia `json:"media,omitempty"`
	// Proposal — задача наблюдения, ждущая подтверждения в приложении.
	// Пусто — ответ не про задачу.
	Proposal *ClientProposal `json:"proposal,omitempty"`
}

// AnswerForClient отвечает на вопрос без Telegram-обвязки.
//
// Порядок тот же, что в мессенджере: команды, подсчёт чисел, просьба про
// медиа, свободный вопрос модели. Меняется только доставка — здесь ответ
// возвращается, а не отправляется.
func (b *Bot) AnswerForClient(ctx context.Context, question string) ClientAnswer {
	return b.answerForClient(ctx, question, "", "")
}

// AnswerForClientAs отвечает от имени конкретного пользователя.
//
// Идентификатор нужен задачам наблюдения: адресат в приложении — это
// пользователь, а не чат Telegram. Без него «мои задачи» не знали бы,
// чьи именно, а созданная задача не имела бы получателя.
func (b *Bot) AnswerForClientAs(ctx context.Context, question string, userID uuid.UUID) ClientAnswer {
	return b.AnswerForClientScopeAs(ctx, question, userID, uuid.Nil)
}

// AnswerForClientScopeAs отвечает в пределах одной камеры.
//
// Зачем область. В карточке камеры человек уже смотрит на неё, и заставлять
// его называть камеру словами — лишняя работа и лишняя ошибка: голосовое
// распознавание путает названия («забор» → «замор»). С областью вопрос
// «что было за час» звучит естественно и не требует ни одного имени.
//
// cameraID == uuid.Nil означает «по всей системе», как раньше.
func (b *Bot) AnswerForClientScopeAs(ctx context.Context, question string, userID, cameraID uuid.UUID) ClientAnswer {
	channel, target := userScope(userID)
	return b.answerForClientScoped(ctx, question, channel, target, cameraID, nil)
}

// CameraVisible — какие камеры пользователь видит в приложении.
//
// All=true — видит все. All=false с пустым списком — не видит ни одной:
// путать «ничего не видно» с «без ограничений» нельзя, это показало бы
// весь парк.
type CameraVisible struct {
	All bool
	IDs []uuid.UUID
}

// allows отвечает, можно ли показывать камеру. nil-ограничитель — старые
// вызовы без учёта прав (Telegram-чат, тесты): камеры видны все.
func (v *CameraVisible) allows(id uuid.UUID) bool {
	if v == nil || v.All {
		return true
	}
	for _, x := range v.IDs {
		if x == id {
			return true
		}
	}
	return false
}

// AnswerForClientVisibleAs — то же, но с кругом видимых пользователю камер.
//
// Зачем. Запись и снимок архива приложение качает отдельным запросом, и
// там права на камеру проверяет HTTP-слой по идентификатору файла. Живой
// кадр («посмотри, что сейчас») приходит прямо в ответе, проверить его
// некому — поэтому камеру для взгляда выбираем только среди видимых:
// иначе вопрос с названием чужой камеры показал бы её кадр.
func (b *Bot) AnswerForClientVisibleAs(ctx context.Context, question string, userID, cameraID uuid.UUID, visible *CameraVisible) ClientAnswer {
	channel, target := userScope(userID)
	return b.answerForClientScoped(ctx, question, channel, target, cameraID, visible)
}

// userScope превращает пользователя приложения в адресата задач наблюдения:
// в приложении адресат — учётная запись, а не чат Telegram.
func userScope(userID uuid.UUID) (channel, target string) {
	if userID == uuid.Nil {
		return "", ""
	}
	return "push", userID.String()
}

// answerForClient — общая реализация ответа для приложения.
//
// watchChannel/watchTarget пусты, когда разговор идёт без учётной записи
// (например, старая версия клиента): тогда команды задач недоступны, а
// остальные ответы работают как раньше.
func (b *Bot) answerForClient(ctx context.Context, question, watchChannel, watchTarget string) ClientAnswer {
	return b.answerForClientScoped(ctx, question, watchChannel, watchTarget, uuid.Nil, nil)
}

// answerForClientScoped — общая реализация ответа с областью камеры.
//
// visible — круг видимых камер; nil означает «без ограничений».
func (b *Bot) answerForClientScoped(ctx context.Context, question, watchChannel, watchTarget string, cameraID uuid.UUID, visible *CameraVisible) ClientAnswer {
	botCfg := b.botSettings(ctx)

	// Вопрос — на уровне debug: по умолчанию не пишется, но включается
	// уровнем журнала, когда нужно понять, почему помощник понял не так.
	log.Debug().Str("question", question).Str("channel", watchChannel).
		Msg("помощник: вопрос")

	if watchTarget != "" {
		if proposal, text, ok := b.watchProposal(ctx, watchChannel, watchTarget, question); ok {
			return ClientAnswer{Text: text, Proposal: proposal}
		}
	}

	if reply, ok := b.localReply(ctx, question); ok {
		return ClientAnswer{Text: plainText(reply)}
	}

	if reply, ok := b.countAnswer(ctx, question); ok {
		return ClientAnswer{Text: reply}
	}

	// «Посмотри, что сейчас» — живой кадр с камеры, а не архив. Проверяем
	// до просьб про медиа: в карточке камеры любая фраза иначе уходит в
	// «последняя запись», и вопрос про настоящее получал бы прошлое.
	if result := b.lookScoped(ctx, question, cameraID, visible); result.Handled {
		if result.Payload != nil {
			caption := plainText(result.Payload.Caption)
			return ClientAnswer{
				Text: caption,
				Media: &ClientMedia{
					Kind:        "photo",
					Caption:     caption,
					Camera:      result.Payload.CameraName,
					When:        result.Payload.When,
					ImageBase64: payloadBase64(result.Payload),
				},
			}
		}
		return ClientAnswer{Text: plainText(result.Message)}
	}

	if result := b.resolveMediaScoped(ctx, question, cameraID); result.Handled {
		if result.Payload != nil {
			caption := plainText(result.Payload.Caption)
			return ClientAnswer{
				Text: caption,
				Media: &ClientMedia{
					Kind:        result.Payload.Kind,
					Caption:     caption,
					Camera:      result.Payload.CameraName,
					When:        result.Payload.When,
					RecordingID: uuidString(result.Payload.RecordingID),
					EventID:     uuidString(result.Payload.EventID),
				},
			}
		}
		return ClientAnswer{Text: plainText(result.Message)}
	}

	// Поиск по описанию — после просьб про медиа.
	//
	// Порядок важен: «покажи видео с курятника» начинается с «покажи», и если
	// проверять поиск раньше, оно уйдёт в архив и ответит «не нашёл», хотя
	// человек просил конкретную камеру. Сначала явная камера, потом слова.
	if result := b.searchMediaScoped(ctx, question, cameraID); result.Handled && result.Payload != nil {
		payload := result.Payload
		return ClientAnswer{
			Text: plainText(payload.Caption),
			Media: &ClientMedia{
				Kind:        payload.Kind,
				Caption:     plainText(payload.Caption),
				Camera:      payload.CameraName,
				When:        payload.When,
				RecordingID: uuidString(payload.RecordingID),
				EventID:     uuidString(payload.EventID),
			},
		}
	}

	if reply, ok := b.searchAnswerScoped(ctx, question, cameraID); ok {
		return ClientAnswer{Text: reply}
	}

	return ClientAnswer{Text: plainText(b.answer(ctx, question, botCfg))}
}

// TranscribeForClient распознаёт голосовой вопрос из приложения.
//
// Модель живёт в детекторе; здесь только запрос по NATS. Пустой текст без
// ошибки означает «речи не разобрал» — это не сбой, а тишина или шум.
func (b *Bot) TranscribeForClient(ctx context.Context, audio []byte) (string, error) {
	if b.asr == nil {
		return "", errors.New("распознавание речи недоступно")
	}
	return b.asr.Transcribe(ctx, audio)
}

// SpeakForClient озвучивает текст для приложения.
//
// Возвращает готовый OGG/Opus. Пусто и ошибка — синтез недоступен: клиент
// покажет текст, а не будет молчать.
func (b *Bot) SpeakForClient(ctx context.Context, text string) ([]byte, error) {
	if b.tts == nil {
		return nil, errors.New("синтез речи недоступен")
	}
	botCfg := b.botSettings(ctx)
	return b.tts.Speak(ctx, text, botCfg.Voice)
}

var tagPattern = regexp.MustCompile(`<[^>]*>`)

// plainText убирает разметку Telegram: в приложении она показывается как
// текст, а подписи собираются с HTML-тегами и экранированием.
func plainText(s string) string {
	s = html.UnescapeString(s)
	s = tagPattern.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// uuidString превращает идентификатор в строку; нулевой — в пустую.
func uuidString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
