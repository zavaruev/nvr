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
	"strings"
	"time"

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
	if cfg.CaptionMaxTokens <= 0 {
		cfg.CaptionMaxTokens = 120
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
// марка, модель, цвет и год машины от движка атрибутов. Зрячая модель
// видит кадр целиком, но на мелкой машине путает марку; готовые признаки
// дают ей то, что она сама разобрать не может, и подпись становится
// конкретной. По такой подписи ищут словами, поэтому важно, чтобы в ней
// оказалось ровно то, что лежит в признаках события.
//
// Пустой facts означает обычную подпись — поведение не меняется.
func (c *Client) CaptionImageFacts(ctx context.Context, jpeg []byte, model string, facts []string) (string, error) {
	if len(jpeg) == 0 {
		return "", fmt.Errorf("пустой кадр")
	}
	if strings.TrimSpace(model) == "" {
		model = "qwen2.5vl:3b"
	}

	prompt := captionPrompt
	if len(facts) > 0 {
		prompt = captionPromptWithFacts(facts)
	}

	body, err := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{{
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
		}},
		// Небольшая температура вместо нуля: при нуле модель на похожих кадрах
		// всегда выбирает один и тот же токен и повторяет подпись дословно,
		// хотя кадры разные.
		"temperature": 0.2,
		"top_p":       0.9,
		"stream":      false,
		// Одно предложение по заданию. Предел в 200 токенов был с запасом,
		// но на медленной карте (P104, ~2,5 токена в секунду) сама генерация
		// и занимала основное время: 200 токенов — это минута. Просим короче
		// (см. captionPrompt) и по умолчанию режем на 120: этого хватает на
		// предложение в 25–30 слов, а время ответа падает почти вдвое.
		// Предел настраивается (CaptionMaxTokens): reasoning-модели сначала
		// тратят бюджет на внутреннее рассуждение, и при 120 ответ приходит
		// пустым — для них стенд поднимает предел через env.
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

	caption := strings.TrimSpace(reply.Choices[0].Message.Content)
	if caption == "" {
		return "", fmt.Errorf("пустая подпись")
	}
	// Некоторые модели любят заключать ответ в кавычки — убираем, чтобы
	// подпись не выглядела как цитата в интерфейсе.
	caption = strings.Trim(caption, "\"'«» \n\t")
	// Модель попросили отвечать «пусто», когда описывать нечего. Возвращаем
	// пустую строку, а не слово: подпись «пусто» в журнале — тот же мусор,
	// только короче.
	if IsEmptyCaption(caption) {
		return "", nil
	}
	return caption, nil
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

// captionPrompt — задание зрячей модели на описание кадра.
//
// Примеры в задании пришлось убрать: модель повторяла их дословно. На
// тёмных ночных кадрах и на кадрах без людей qwen2.5vl:3b выдавала ровно
// подставленный образец («Мужчина в синей куртке идёт к калитке») — за месяц
// таких подписей набралось 52 штуки на событиях, где не было ни человека,
// ни калитки. Теперь в задании нет ни одного содержательного примера, за
// который можно зацепиться.
//
// Явный маркер «пусто» нужен, чтобы у модели был законный способ сказать
// «ничего не разобрать»: без него она обязана что-то назвать и называет
// первое правдоподобное, то есть выдумывает.
const captionPrompt = `Опиши кадр с камеры видеонаблюдения одним коротким предложением по-русски, не больше 20 слов.
Скажи, кто или что в кадре, цвет одежды человека или цвет машины и обстановку,
если она различима.
Пиши только то, что действительно видно на этом кадре. Ничего не придумывай:
если людей и машин не видно, не упоминай их.
Если кадр тёмный, размытый или на нём нечего описать, ответь одним словом: пусто.
Не пиши «на кадре», «на снимке», «видно». Без вступлений, без кавычек и без примеров.`

// captionFactsPrompt — задание для кадра, где система уже знает машину.
//
// Отличий от обычного задания три, и все существенные:
//
//  1. Признаки стоят ДО описания обстановки: модель читает их раньше
//     картинки и не успевает придумать своё описание машины, которое
//     потом пришлось бы согласовывать.
//  2. Сказано «не спорь»: без этого VLM на тёмном кадре называет белую
//     машину серой, и в подписи появляется цвет, которого нет в признаках.
//     По подписи ищут, и расхождение с признаками — это два разных ответа
//     на один вопрос.
//  3. Разрешено добавить обстановку: признаки описывают только машину,
//     а подпись — кадр целиком (двор, ворота, снег).
const captionFactsPrompt = `Опиши кадр с камеры видеонаблюдения одним коротким предложением по-русски, не больше 20 слов.
%s
Это проверенные признаки: называй машину так же и не спорь с ними — не меняй цвет, марку, модель и год.
Если в кадре несколько машин, опиши ту, к которой относятся признаки.
Добавь, что происходит вокруг: кто ещё в кадре и какая обстановка, если это различимо.
Пиши только то, что действительно видно. Ничего не придумывай.
Если кадр тёмный, размытый или на нём нечего описать, ответь одним словом: пусто.
Не пиши «на кадре», «на снимке», «видно». Без вступлений, без кавычек и без примеров.`

// captionPromptWithFacts подставляет признаки в задание.
//
// Строки-признаки приходят уже по-русски и по одной на строку — так модель
// читает их как список фактов, а не как часть фразы.
func captionPromptWithFacts(facts []string) string {
	return fmt.Sprintf(captionFactsPrompt, strings.Join(facts, "\n"))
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
