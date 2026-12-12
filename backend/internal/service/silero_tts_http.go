package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPTTS синтезирует речь внешним сервисом silero-tts (контракт
// OpenAI POST /v1/audio/speech, модель Silero v5_6_ru для русского,
// v3_en для английского, Piper для корейского и китайского).
//
// Зачем внешний сервис, если синтез уже есть в детекторе. Детекторный
// v4_ru не умеет простановку ударений/ё и перевод цифр словами, а на
// тексте не русскими буквами молча отдавал пустой звук: фраза
// «принималась» интерфейсом и не доходила до камеры без единой
// ошибки в ответе. Внешний сервис на такой текст отвечает громкой
// ошибкой, а русскую речь синтезирует заметно естественнее.
//
// Формат ответа задаётся Format: камера перекодирует любой файл сама
// (ffmpeg определяет по заголовку), а голосовым сообщениям Telegram
// нужен именно OGG/Opus — там формат задают ogg.
type HTTPTTS struct {
	baseURL string
	format  string
	client  *http.Client
}

// NewHTTPTTS создаёт синтезатор по адресу внешнего сервиса (без пути
// /v1/audio/speech — его добавляет сам клиент). Формат по умолчанию —
// wav; для Telegram-голосовых нужен WithFormat("ogg").
func NewHTTPTTS(baseURL string) *HTTPTTS {
	return &HTTPTTS{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		format:  "wav",
		client:  &http.Client{},
	}
}

// WithFormat задаёт response_format внешнего сервиса. Возвращает
// КОПИЮ: исходный синтезатор остаётся с прежним форматом. Иначе
// tgSpeaker (ogg для Telegram) и speakSynth (wav для камер) делили
// бы один указатель, и второй запрос молча уезжал бы в ogg.
func (t *HTTPTTS) WithFormat(format string) *HTTPTTS {
	cp := *t
	if strings.TrimSpace(format) != "" {
		cp.format = strings.TrimSpace(format)
	}
	return &cp
}

type httpTTSRequest struct {
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
}

// Speak синтезирует текст и возвращает аудиофайл в формате Format.
// Пустой ответ внешнего сервиса считаем ошибкой, а не фразой:
// молчаливый «успех» с пустым звуком и был исходным багом.
func (t *HTTPTTS) Speak(ctx context.Context, text, voice string) ([]byte, error) {
	if t == nil || t.baseURL == "" {
		return nil, fmt.Errorf("синтез речи не настроен: не задан адрес silero-tts")
	}
	// Пустой голос не подменяем русским дефолтом: синтезатор сам
	// выберет голос языка текста (en/ko/zh с aidar получили бы 400).
	format := t.format
	if format == "" {
		format = "wav"
	}

	payload, err := json.Marshal(httpTTSRequest{
		Input:          text,
		Voice:          voice,
		ResponseFormat: format,
	})
	if err != nil {
		return nil, err
	}

	// Синтез фразы занимает доли секунды; 60 с — тот же бюджет, что у
	// NATS-клиента детектора: зависший сервис не должен держать
	// очередь озвучки и ответ бота.
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/v1/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("silero-tts: %w", err)
	}
	defer resp.Body.Close()

	// Ответ — одна фраза, мегабайты не нужны: лимит защищает от
	// случайно отданного HTML вместо звука.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("silero-tts: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return nil, fmt.Errorf("silero-tts: статус %d: %s", resp.StatusCode, detail)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("silero-tts вернул пустой звук")
	}
	return body, nil
}
