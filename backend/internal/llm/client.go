// Package llm — разбор запроса оператора языковой моделью.
//
// Модель не входит в этот код и не запускается вместе с бэкендом: она живёт
// отдельным сервисом с OpenAI-совместимым API (Ollama, llama.cpp, vLLM).
// Причина в железе: на сервере с видеокартой можно взять модель крупнее,
// на слабом процессоре — маленькую, а контракт обращения один.
//
// Задача модели узкая — превратить фразу «женщина в красном платье у
// калитки» в набор классов и цветов, которые понимает поиск. Всё остальное
// (векторы, точные признаки) делает обычный код: если модель недоступна или
// ответила мусором, поиск работает по словарю, а не ломается.
package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/nvr/backend/internal/textsearch"
	"golang.org/x/image/draw"
)

// Config — настройки подключения к OpenAI-совместимому серверу.
type Config struct {
	// BaseURL — адрес вида http://ollama:11434/v1. Пусто — разбор
	// запросов моделью выключен.
	BaseURL string
	// Model — имя модели на этом сервере (например qwen2.5:3b-instruct).
	Model string
	// APIKey — ключ, если сервер его требует. У локальной Ollama его нет.
	APIKey string
	// Timeout ограничивает ожидание ответа: поиск в архиве не должен
	// зависать на минуту, если модель загружается.
	Timeout time.Duration
	// CaptionTimeout — отдельный лимит для описания кадра. Зрячая модель
	// разбирает картинку по плиткам, и на процессоре одно описание идёт
	// дольше, чем поиск по тексту; общий таймаут обрывал бы его.
	CaptionTimeout time.Duration
	// CaptionMaxTokens — предел длины ответа модели при описании кадра.
	// Настраивается, а не зашит в запрос: локальной модели на слабой
	// видеокарте большой предел только добавляет минут ожидания, а
	// reasoning-модели облачных провайдеров сначала тратят сотни токенов
	// на внутреннее рассуждение — при малом пределе ответ обрывается
	// до того, как модель начнёт собственно подпись, и приходит пустым.
	CaptionMaxTokens int
}

// Client обращается к модели.
type Client struct {
	cfg  Config
	http *http.Client
	// vision — клиент для запросов с картинкой: у него свой, более
	// длинный таймаут (см. Config.CaptionTimeout).
	vision *http.Client
}

// Parsed — то, что модель вытащила из фразы.
//
// Классы и цвета приходят по-английски: так они записаны в базе, и так их
// понимает CLIP. Ключевые слова — значимые слова запроса без служебных.
type Parsed struct {
	Classes  []string `json:"classes"`
	Colors   []string `json:"colors"`
	Keywords []string `json:"keywords"`
	// Vehicle — марка и модель машины латиницей, как их хранит движок
	// атрибутики («Тойота Камри» → ["toyota", "camry"]). Нужен именно
	// перевод: в базе значения латиницей, и запрос по-русски иначе не
	// совпадёт ни с чем.
	Vehicle []string `json:"vehicle"`
}

// New собирает клиент. Пустой BaseURL означает «модели нет» — вернётся nil,
// и вызывающий код обязан это учитывать.
func New(cfg Config) *Client {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Model == "" {
		cfg.Model = "qwen2.5:3b-instruct"
	}
	if cfg.CaptionTimeout <= 0 {
		cfg.CaptionTimeout = 2 * time.Minute
	}
	// Дефолт 160, а не прежние 120: подпись собирается в JSON-обёртке
	// (см. captionDescribePrompt), и при малом пределе ответ обрежется
	// посередине JSON — событие останется без подписи. На медленной
	// карте предел по-прежнему регулируется через env
	// (CAPTION_MAX_TOKENS): заданное значение здесь не перезаписывается.
	if cfg.CaptionMaxTokens <= 0 {
		cfg.CaptionMaxTokens = 160
	}
	return &Client{
		cfg:    cfg,
		http:   &http.Client{Timeout: cfg.Timeout},
		vision: &http.Client{Timeout: cfg.CaptionTimeout},
	}
}

// Enabled сообщает, настроен ли разбор запросов моделью.
func (c *Client) Enabled() bool { return c != nil }

// prompt собирает задание модели.
//
// Список допустимых значений дан явно: модель не должна придумывать
// «велосипедиста» или «тёмно-бордовый», которых в базе нет. Ответ просим
// строго JSON, без пояснений — иначе разбирать его придётся регулярками.
func prompt(query string) string {
	return `Ты помогаешь искать события в архиве видеонаблюдения.
Разбери запрос оператора и верни ТОЛЬКО JSON без пояснений и без markdown.
Поля:
  "classes" — классы объектов из списка: person, car, truck, bus, motorcycle, bicycle, cat, dog, bird;
  "colors" — цвета из списка: red, orange, yellow, green, cyan, blue, purple, pink, brown, white, grey, black;
  "keywords" — значимые слова запроса, которых нет в первых двух полях (например "калитка", "двор");
  "vehicle" — марка и модель машины ЛАТИНИЦЕЙ, как в справочнике моделей:
      "Тойота Камри" → ["toyota", "camry"], "Киа Рио" → ["kia", "rio"],
      "ВАЗ 2110" → ["lada", "2110"].
      Если марка или модель не названы или не уверен в написании — пустой массив.
Правила:
  - если признак не назван, верни пустой массив;
  - женщина, мужчина, ребёнок, человек — это person;
  - одежда (платье, куртка, каска) — тоже person;
  - цвет одежды относи к colors;
  - название модели машины (камри, октавия, 2110) — это vehicle и classes ["car"];
  - ничего не придумывай сверх списков;
  - в "vehicle" переводи только реальные марки и модели, не цвета и не классы.
Примеры:
Запрос: "красная ваз 2110"
{"classes":["car"],"colors":["red"],"keywords":[],"vehicle":["lada","2110"]}
Запрос: "красная камри"
{"classes":["car"],"colors":["red"],"keywords":[],"vehicle":["toyota","camry"]}
Запрос: "женщина в красном платье"
{"classes":["person"],"colors":["red"],"keywords":[],"vehicle":[]}
Запрос: ` + strconvQuote(query)
}

// strconvQuote оборачивает строку в кавычки с экранированием: запрос
// приходит от оператора, и кавычка внутри не должна ломать задание.
func strconvQuote(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// chatRequest — тело запроса к OpenAI-совместимому API.
type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	// Stream выключен: ответ нужен целиком и сразу.
	Stream bool `json:"stream"`
	// MaxTokens ограничивает ответ. Без него модель на картинке склонна
	// «растекаться»: в замере описание кадра ушло на 2950 токенов и
	// минуту работы вместо секунды, а очередь подписей всё это время
	// стоит. Значение с запасом к нашим заданиям (разбор — JSON на
	// десяток полей, описание — одно предложение).
	MaxTokens int `json:"max_tokens,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// ParseQuery просит модель разобрать фразу.
//
// Ошибка означает «модель недоступна или ответила не по формату»; в этом
// случае вызывающий код обязан перейти на словарь, а не отвечать оператору
// ошибкой.
func (c *Client) ParseQuery(ctx context.Context, query string) (*Parsed, error) {
	if strings.TrimSpace(query) == "" {
		return &Parsed{}, nil
	}

	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "user", Content: prompt(query)},
		},
		// Ноль — детерминированный ответ: разбор запроса не место
		// для творчества.
		Temperature: 0,
		// Ответ — короткий JSON; если модель начнёт пояснять, лучше
		// оборвать её, чем ждать таймаута.
		MaxTokens: 256,
	})
	if err != nil {
		return nil, err
	}

	url := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Ограничиваем чтение: ответ модели — это сотни байт, а не мегабайты.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("модель ответила %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}

	var reply chatResponse
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, fmt.Errorf("некорректный ответ модели: %w", err)
	}
	if reply.Error != nil && reply.Error.Message != "" {
		return nil, fmt.Errorf("модель вернула ошибку: %s", reply.Error.Message)
	}
	if len(reply.Choices) == 0 {
		return nil, fmt.Errorf("модель не вернула ответ")
	}

	parsed, err := parseContent(reply.Choices[0].Message.Content)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

// Warm загружает модель до первого запроса оператора.
//
// На процессоре первый вызов занимает десятки секунд: Ollama читает веса
// с диска. Без прогрева первый же поиск оператора упирается в таймаут и
// уходит на словарь — снаружи это выглядит как «модель не работает».
func (c *Client) Warm(ctx context.Context) {
	if c == nil {
		return
	}
	// Свой лимит на прогрев: он длиннее обычного запроса и не должен
	// зависеть от настройки таймаута поиска.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, _ = c.ParseQuery(ctx, "человек")
}

// CaptionResult — что зрячая модель сказала о кадре.
type CaptionResult struct {
	// Description — описание кадра по-русски. Пустое, если описывать нечего.
	Description string
	// Plates — номера машин, прочитанные с кадра. Только те, что прошли
	// проверку вида записи (см. sanitizePlates): модель возвращает сюда и
	// строку «[]», и время с карточки кадра.
	Plates []string
}

// CaptionImage описывает кадр одним-двумя предложениями по-русски.
//
// Запрос идёт в тот же OpenAI-совместимый API, но с картинкой: content —
// массив частей, где image_url — data-URI с base64. Формат поддерживают
// и Ollama, и vLLM, поэтому подпись не привязывает нас к одному серверу.
//
// model передаётся отдельно: для подписей нужна зрячая модель (VLM), она
// почти всегда другая, чем модель разбора запросов.
func (c *Client) CaptionImage(ctx context.Context, jpeg []byte, model string) (string, error) {
	return c.CaptionImageFacts(ctx, jpeg, model, nil)
}

// CaptionImageFacts описывает кадр с подсказкой от другой модели.
//
// facts — проверенные признаки, которые знает система помимо картинки:
// марка, модель, цвет и год машины от движка атрибутов, а у замера
// скорости — ещё и километры в час. Зрячая модель видит кадр целиком, но на
// мелкой машине путает марку; готовые признаки дают ей то, что она сама
// разобрать не может, и подпись становится конкретной. По такой подписи
// ищут словами, поэтому важно, чтобы в ней оказалось ровно то, что лежит в
// признаках события.
//
// Пустой facts означает обычную подпись — поведение не меняется.
func (c *Client) CaptionImageFacts(ctx context.Context, jpeg []byte, model string, facts []string) (string, error) {
	mode := CaptionModeDescribe
	if len(facts) > 0 {
		mode = CaptionModeAll
	}
	res, err := c.CaptionFrame(ctx, jpeg, model, facts, mode)
	if err != nil {
		return "", err
	}
	return res.Description, nil
}

// CaptionFrame описывает кадр и заодно просит модель прочитать номера.
//
// Описание и номера приходят одним JSON-объектом, поэтому и возвращаются
// вместе: разбирать ответ дважды незачем, а нумерация нужна там, где
// событие — машина.
//
// mode выбирает вызывающий код: номера спрашивают только там, где они бывают
// (кадр с машиной), — на кадре с человеком или с собакой номер был бы
// выдумкой.
func (c *Client) CaptionFrame(ctx context.Context, jpeg []byte, model string, facts []string, mode CaptionMode) (CaptionResult, error) {
	reply, err := c.captionRequest(ctx, jpeg, model, captionPromptFor(mode, facts))
	if err != nil {
		return CaptionResult{}, err
	}
	res := parseCaptionReply(reply)
	res.Description = cleanCaption(res.Description)
	return res, nil
}

// CaptionPlates читает с кадра только номера, без описания.
//
// Отдельный режим для случая, когда описание не нужно, а нужен один номер:
// модель не пишет описание вовсе (description: null) и не тратит на него
// время — на медленной карте это половина ответа.
func (c *Client) CaptionPlates(ctx context.Context, jpeg []byte, model string) ([]string, error) {
	reply, err := c.captionRequest(ctx, jpeg, model, captionPromptFor(CaptionModePlates, nil))
	if err != nil {
		return nil, err
	}
	return parseCaptionReply(reply).Plates, nil
}

// captionRequest отправляет зрячей модели кадр с заданием и возвращает
// текст ответа.
//
// Системная роль — по-английски и про JSON: с ней qwen2.5vl отвечает
// разбираемым объектом, а без неё — то JSON, то фразой в прозе, и ответ
// приходится разбирать двумя способами (второй способ оставлен как
// страховка, см. parseCaptionReply).
func (c *Client) captionRequest(ctx context.Context, jpeg []byte, model, prompt string) (string, error) {
	if len(jpeg) == 0 {
		return "", fmt.Errorf("пустой кадр")
	}
	if strings.TrimSpace(model) == "" {
		model = "qwen2.5vl:3b"
	}

	body, err := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "system", "content": captionSystemPrompt},
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": prompt},
					{
						"type": "image_url",
						"image_url": map[string]string{
							"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(shrinkForCaption(jpeg)),
						},
					},
				},
			},
		},
		// Небольшая температура вместо нуля: при нуле модель на похожих кадрах
		// всегда выбирает один и тот же токен и повторяет подпись дословно,
		// хотя кадры разные.
		"temperature": 0.2,
		"top_p":       0.9,
		"stream":      false,
		// Предел настраивается (CaptionMaxTokens), а не зашит в запрос:
		// описание — одно-два предложения плюс обёртка JSON
		// (см. captionDescribePrompt), и обрыв посреди JSON оставил бы
		// событие без подписи, поэтому дефолт поднят до 160 (см. New).
		// На медленной карте (P104, ~2,5 токена в секунду) сама генерация
		// и занимает основное время, и там предел по-прежнему
		// регулируется через env; reasoning-модели при малом пределе
		// сначала тратят бюджет на внутреннее рассуждение и отвечают
		// пусто — им тоже нужен запас.
		"max_tokens": c.cfg.CaptionMaxTokens,
	})
	if err != nil {
		return "", err
	}

	url := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.visionHTTP().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("модель ответила %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}

	var reply chatResponse
	if err := json.Unmarshal(data, &reply); err != nil {
		return "", fmt.Errorf("некорректный ответ модели: %w", err)
	}
	if reply.Error != nil && reply.Error.Message != "" {
		return "", fmt.Errorf("модель вернула ошибку: %s", reply.Error.Message)
	}
	if len(reply.Choices) == 0 {
		return "", fmt.Errorf("модель не вернула ответ")
	}

	answer := strings.TrimSpace(reply.Choices[0].Message.Content)
	if answer == "" {
		return "", fmt.Errorf("пустая подпись")
	}
	return answer, nil
}

// cleanCaption приводит описание в вид, в котором его читает оператор.
//
// Модель любит заключать фразу в кавычки и начинать её словами «на кадре»:
// подпись висит под снимком, и такое начало — лишний шум в журнале. Просьбу
// в задании qwen2.5vl игнорирует, поэтому убираем сами — это то же самое,
// что уже делали с кавычками.
func cleanCaption(text string) string {
	text = strings.TrimSpace(text)
	text = strings.Trim(text, "\"'«»")
	text = strings.TrimSpace(text)
	text = trimFrameWords(text)
	// Модель попросили вернуть пустое описание, когда описывать нечего.
	// Отдаём пустую строку, а не слово: подпись «пусто» в журнале — тот же
	// мусор, только короче.
	if IsEmptyCaption(text) {
		return ""
	}
	return text
}

// trimFrameWords снимает вступление «на кадре» и поднимает первую букву.
//
// «На кадре видна улица» → «Видна улица». Если после вступления ничего не
// осталось, текст возвращается как есть: пустым подпись сделает уже
// IsEmptyCaption.
func trimFrameWords(text string) string {
	lower := strings.ToLower(text)
	for _, prefix := range captionFrameWords {
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		rest := strings.TrimSpace(text[len(prefix):])
		rest = strings.TrimLeft(rest, " \t:—–-,")
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return text
		}
		return capitalizeFirst(rest)
	}
	return text
}

// capitalizeFirst поднимает первую букву строки.
func capitalizeFirst(text string) string {
	runes := []rune(text)
	if len(runes) == 0 {
		return text
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// captionFrameWords — вступления, с которых модель начинает подпись.
var captionFrameWords = []string{
	"на кадре", "на снимке", "на изображении", "на фото",
}

// parseCaptionReply разбирает ответ модели: JSON с описанием и номерами.
//
// Разбор намеренно прощает модели всё, кроме потери текста:
//   - обёртка в markdown и пояснения до/после — берём от первой «{» до
//     последней «}»;
//   - обрезанный по max_tokens JSON — вытаскиваем поле description
//     по отдельности;
//   - ответ вообще без JSON (другая модель, старая версия) — считаем
//     весь текст описанием, как было до перехода на JSON.
func parseCaptionReply(content string) CaptionResult {
	raw := strings.TrimSpace(content)
	start := strings.Index(raw, "{")
	if start >= 0 {
		if end := strings.LastIndex(raw, "}"); end > start {
			var payload struct {
				Description *string  `json:"description"`
				Plates      []string `json:"plates"`
			}
			if err := json.Unmarshal([]byte(raw[start:end+1]), &payload); err == nil {
				res := CaptionResult{Plates: sanitizePlates(payload.Plates)}
				if payload.Description != nil {
					res.Description = *payload.Description
				}
				return res
			}
		}
		// JSON не закрылся (обрыв по max_tokens) или разобрался не до конца:
		// текст описания в ответе уже есть, и терять его незачем.
		if desc, ok := captionDescriptionField(raw); ok {
			return CaptionResult{Description: desc}
		}
	}
	return CaptionResult{Description: raw}
}

// captionDescriptionRe ищет поле description в обрезанном JSON.
var captionDescriptionRe = regexp.MustCompile(`"description"\s*:\s*"((?:[^"\\]|\\.)*)"`)

// captionDescriptionField достаёт описание из JSON, который не закрылся.
func captionDescriptionField(raw string) (string, bool) {
	m := captionDescriptionRe.FindStringSubmatch(raw)
	if m == nil {
		return "", false
	}
	var desc string
	if err := json.Unmarshal([]byte(`"`+m[1]+`"`), &desc); err != nil {
		return m[1], true
	}
	return desc, true
}

// sanitizePlates оставляет в ответе модели только то, что похоже на номер.
//
// Проверка нужна из-за наблюдаемых выходок qwen2.5vl: на просьбу «верни []»
// модель возвращает ["[]"] — строку, а не пустой список; время с
// впечатанной в кадр карточки («01.01.2027 15:40:41») считает номером, а на
// кадре машины без читаемого номера однажды выдала «A12345». Такой номер
// хуже, чем никакого: поиск по архиву начнёт находить чужое событие.
//
// Оставшиеся номера приводятся к тому же виду, в каком их хранит журнал
// (textsearch.PlateNorm): верхний регистр, кириллица-двойник → латиница,
// без разделителей. «А 123 ВС 77» и «A123BC77» — один номер, и поиск
// обязан находить оба написания.
func sanitizePlates(plates []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, plate := range plates {
		plate = strings.TrimSpace(strings.Trim(plate, "\"'«»"))
		if !looksLikePlate(plate) {
			continue
		}
		stored := textsearch.PlateNorm(plate)
		if stored == "" || seen[stored] {
			continue
		}
		seen[stored] = true
		out = append(out, stored)
	}
	return out
}

// looksLikePlate проверяет, что строка может быть номером.
//
// Букв и цифр требуем минимум по две: номер без букв («123456») или с одной
// буквой («A12345») — это не номер, а правдоподобная выдумка модели.
// Алфавит — только латиница и кириллица: иероглифы журнал не хранит, и
// после нормализации от «京A12345» осталась бы половина номера.
func looksLikePlate(plate string) bool {
	runes := []rune(plate)
	if len(runes) < 5 || len(runes) > 14 {
		return false
	}
	var letters, digits int
	for _, r := range runes {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z',
			r >= 'А' && r <= 'Я', r >= 'а' && r <= 'я', r == 'Ё', r == 'ё':
			letters++
		case r >= '0' && r <= '9':
			digits++
		case r == ' ' || r == '-':
			// «А123ВС 77» — код региона через пробел.
		default:
			return false
		}
	}
	return letters >= 2 && digits >= 2
}

// IsEmptyCaption сообщает, что модель не нашла на кадре ничего описуемого.
//
// Список намеренно короткий и точный: пустая подпись означает «объектов не
// видно», и подставлять сюда похожие по смыслу фразы нельзя — «нет движения»
// или «ничего не произошло» описывают кадр содержательно и должны остаться.
func IsEmptyCaption(text string) bool {
	t := strings.ToLower(strings.Trim(text, " \n\t.!«»\"'"))
	switch t {
	case "", "пусто", "empty", "none", "nothing":
		return true
	}
	return false
}

// visionHTTP возвращает клиент для запросов с картинкой.
//
// Отдельный клиент, потому что таймаут поиска (десятки секунд) для
// описания кадра мал: зрячая модель разбирает картинку по плиткам, и на
// процессоре одно описание идёт дольше, чем поиск по тексту.
func (c *Client) visionHTTP() *http.Client {
	if c.vision != nil {
		return c.vision
	}
	return c.http
}

// maxCaptionSide — длинная сторона кадра, который уходит зрячей модели.
//
// Камера отдаёт 1920×1080, а модель режет картинку на плитки 448×448 и
// каждую прогоняет отдельно: полный кадр — это шесть плиток, тысячи
// токенов и десятки секунд на процессоре. Для описания («человек в красной
// куртке у калитки») такого разрешения хватает с запасом.
const maxCaptionSide = 1024

// shrinkForCaption уменьшает кадр перед отправкой модели.
//
// Если кадр меньше предела или не разбирается как JPEG, возвращается
// исходный: описание лучше получить по полному кадру, чем не получить
// вовсе.
func shrinkForCaption(jpegBytes []byte) []byte {
	src, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return jpegBytes
	}
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= maxCaptionSide && height <= maxCaptionSide {
		return jpegBytes
	}

	scale := float64(maxCaptionSide) / float64(width)
	if height > width {
		scale = float64(maxCaptionSide) / float64(height)
	}
	dstW := int(float64(width) * scale)
	dstH := int(float64(height) * scale)
	if dstW <= 0 || dstH <= 0 {
		return jpegBytes
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, bounds, draw.Src, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82}); err != nil {
		return jpegBytes
	}
	return buf.Bytes()
}

// captionSystemPrompt — системная роль зрячей модели.
//
// Формулировка взята у коллег из соседнего проекта: она держит модель в
// JSON. Без неё qwen2.5vl на одном и том же задании отвечает то объектом,
// то прозой, и подпись приходится разбирать двумя способами.
const captionSystemPrompt = `You are a precise CCTV vision assistant. Always respond with valid JSON only, without markdown or commentary.`

// captionSubject — то, что видит модель. Подставляется вместо subjectMark.
const captionSubject = "кадр с камеры видеонаблюдения"

// subjectMark — место под кадр в заданиях ниже.
const subjectMark = "{{subject}}"

// CaptionMode — что именно спросить у модели об одном и том же кадре.
type CaptionMode int

const (
	// CaptionModeAll — описание и номера: для кадра, где может быть номер.
	CaptionModeAll CaptionMode = iota
	// CaptionModeDescribe — только описание: для остальных кадров.
	CaptionModeDescribe
	// CaptionModePlates — только номера, без описания.
	CaptionModePlates
)

// captionAllPrompt — режим «всё»: описание и номера.
//
// Примеры в задании держать нельзя: модель повторяла их дословно и на
// тёмных ночных кадрах выдавала подставленный образец. Здесь примеров нет,
// кроме формата ответа.
const captionAllPrompt = `Проанализируй {{subject}}.
1) Напиши по-русски (строго на русском языке!) краткое фактическое описание в 1–2 предложениях: машины, люди, действия. Не выдумывай детали.
2) Добавь автомобильные номера ТОЛЬКО если каждая буква и цифра крупные, чёткие и на 100% читаемы; размытые/мелкие номера НЕ угадывай (верни []).
Верни ТОЛЬКО JSON: {"description": "...", "plates": ["..."]}.`

// captionDescribePrompt — режим «описание»: только текст, без номеров.
const captionDescribePrompt = `Опиши по-русски в 1–2 коротких фактических предложениях, что видно и происходит на {{subject}} (машины, цвет, люди, действия). Не выдумывай детали, которых не видно. Пиши строго на русском языке. Верни ТОЛЬКО JSON: {"description": "...", "plates": []}.`

// captionPlatesPrompt — режим «номера»: только номера.
const captionPlatesPrompt = `Прочитай автомобильные номера на {{subject}}. Добавляй номер ТОЛЬКО если каждая буква и цифра крупные, чёткие и читаются на 100% без догадок. Если номер мелкий, размытый или нечитаемый — верни пустой массив []. Верни ТОЛЬКО JSON: {"description": null, "plates": ["НОМЕР1"]}.`

// captionNothingLine — законный способ сказать «описывать нечего».
//
// Без него у модели нет выхода, кроме описания: на тёмном кадре она выдаёт
// «Кадр полностью чёрный, ничего не видно» и такое описание попадает в
// журнал. Проверено на живом кадре: формулировка «верни пустое описание»
// бесполезна — модель всё равно описывает темноту, а «не описывай сам кадр»
// работает.
const captionNothingLine = `Если на кадре нечего описать (тёмный, размытый или пустой кадр) — не описывай сам кадр, верни ровно {"description": "", "plates": []}.`

// captionPromptFor собирает задание выбранного режима.
//
// Проверенные признаки ставятся сразу после «кадра», до требований к
// описанию: модель читает их раньше картинки и не успевает придумать своё
// описание машины, которое потом пришлось бы согласовывать.
func captionPromptFor(mode CaptionMode, facts []string) string {
	subject := captionSubject
	if len(facts) > 0 {
		subject += captionFactsBlock(facts)
	}

	var prompt string
	switch mode {
	case CaptionModePlates:
		prompt = captionPlatesPrompt
	case CaptionModeDescribe:
		prompt = captionDescribePrompt
	default:
		prompt = captionAllPrompt
	}
	prompt = strings.Replace(prompt, subjectMark, subject, 1)
	if mode != CaptionModePlates {
		prompt += "\n" + captionNothingLine
	}
	return prompt
}

// captionFactsBlock — проверенные признаки отдельным абзацем под кадром.
//
// Строки-признаки приходят уже по-русски и по одной на строку — так модель
// читает их как список фактов, а не как часть фразы.
//
// «Не спорь» — главная часть абзаца: без неё VLM на тёмном кадре называет
// белую машину серой, и в подписи появляется цвет, которого нет в
// признаках. По подписи ищут, и расхождение с признаками — это два разных
// ответа на один вопрос.
//
// Если среди признаков есть скорость, отдельно просим назвать её в подписи:
// без этой просьбы qwen2.5vl:7b пересказывает цвет и направление, а число
// пропускает — проверено на живом кадре (скорость в кадре не видна, и
// модель считает её необязательной подробностью).
func captionFactsBlock(facts []string) string {
	joined := strings.Join(facts, "\n")
	for _, f := range facts {
		if strings.Contains(f, "км/ч") {
			joined += "\nСкорость обязательно назови в подписи числом и «км/ч»."
			break
		}
	}
	return "\nЭто проверенные признаки: называй машину так же и не спорь с ними — не меняй цвет, марку, модель и год.\n" + joined
}

// parseContent вытаскивает JSON из ответа модели.
//
// Модели любят обернуть JSON в markdown или добавить пояснение до/после.
// Поэтому берём первую «{» и последнюю «}»: это надёжнее, чем просить
// «только JSON» и надеяться.
func parseContent(content string) (*Parsed, error) {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("в ответе модели нет JSON")
	}

	var parsed Parsed
	if err := json.Unmarshal([]byte(content[start:end+1]), &parsed); err != nil {
		return nil, fmt.Errorf("не удалось разобрать JSON модели: %w", err)
	}
	return &parsed, nil
}

// answerPrompt — задание модели для ответа на вопрос оператора.
//
// Сводку передаём как факты, а не как «контекст диалога»: у модели нет
// истории переписки, и всё, что она знает о системе, — этот список.
// Запреты в конце важнее остального: без них модель начинает объяснять,
// как работает видеонаблюдение, вместо того чтобы ответить по делу.
const answerPrompt = `Ты голосовой помощник системы видеонаблюдения.
Отвечай по-русски, кратко: два-четыре предложения, без вступлений и без
пересказа вопроса. Пользуйся ТОЛЬКО фактами из сводки ниже. Если в сводке
нет ответа — скажи «В сводке таких данных нет» и предложи открыть страницу
событий. Не придумывай названия камер, числа и время. Если человек
здоровается — поздоровайся и коротко скажи, что происходит по сводке.
Разметку не используй, кроме перечисления строками с «•».

Про вопросы о прошлом:
- если человек спрашивает о том, что было раньше («когда», «где», «был ли»,
  «видел ли»), или просто называет объект без вопроса о текущем состоянии,
  а в сводке этого нет — не отвечай «в сводке таких данных нет». Скажи, что
  искать нужно в архиве, и предложи готовую фразу: «Скажите «найди …», и я
  поищу в записях»;
- сводка — это только сегодняшние счётчики. Отсутствие в ней события не
  значит, что события не было.

Про количество:
- если спрашивают, сколько было машин, людей или животных, называй число
  СОБЫТИЙ и говори это словом («событий»), а не «машин проехало»: одна
  машина за поездку даёт несколько событий, и «340 машин» было бы неправдой;
- в сводке есть отдельная строка «Транспорт»: бери число оттуда, а не
  складывай классы сам;
- если человек спросил про машины, уместно добавить, что в это число
  входят и грузовики с автобусами, когда они были.`

// Answer отвечает на вопрос оператора по сводке состояния системы.
//
// Отдельный метод, а не ParseQuery: там задача узкая — вытащить признаки
// для поиска, и ответ строго JSON. Здесь наоборот: свободный текст для
// человека, и общий формат запроса только совпадает.
func (c *Client) Answer(ctx context.Context, question, contextText, extraPrompt string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("модель не настроена")
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return "", nil
	}

	// Дополнительная инструкция из настроек бота — про лексику объекта
	// («проходная», «склад №2»). Она дополняет встроенную, а не заменяет
	// её: правила про числа и запрет придумывать остаются в силе.
	system := answerPrompt
	if extra := strings.TrimSpace(extraPrompt); extra != "" {
		system += "\n\nУказания объекта (соблюдай их вместе с правилами выше):\n" + extra
	}

	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: "Сводка:\n" + contextText + "\n\nВопрос: " + question},
		},
		// Небольшая температура: ответ должен быть по фактам, но не
		// повторять одну и ту же формулировку слово в слово.
		Temperature: 0.2,
		// Четыре предложения — это меньше 300 токенов; предел обрывает
		// модель, если она начнёт рассуждать.
		MaxTokens: 400,
	})
	if err != nil {
		return "", err
	}

	url := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("модель ответила %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}

	var reply chatResponse
	if err := json.Unmarshal(data, &reply); err != nil {
		return "", fmt.Errorf("некорректный ответ модели: %w", err)
	}
	if reply.Error != nil && reply.Error.Message != "" {
		return "", fmt.Errorf("модель вернула ошибку: %s", reply.Error.Message)
	}
	if len(reply.Choices) == 0 {
		return "", fmt.Errorf("модель не вернула ответ")
	}
	return strings.TrimSpace(reply.Choices[0].Message.Content), nil
}
