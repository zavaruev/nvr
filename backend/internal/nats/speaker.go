package nats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/nats-io/nats.go"
)

// SpeakerSubject — тема запроса «звук → вектор говорящего».
//
// Модель голосовых отпечатков (CAM++ через sherpa-onnx) живёт в контейнере
// детектора: там уже есть декодер звука (ffmpeg) и кэш моделей. Бэкенду
// нужен только вектор, поэтому здесь тонкий клиент, как у ASR.
const SpeakerSubject = "ai.speaker.embed"

// ErrSpeakerUnavailable — модель голоса не загружена или детектор не отвечает.
var ErrSpeakerUnavailable = errors.New("вектор голоса недоступен")

// SpeakerEmbedder считает вектор говорящего через детектор.
type SpeakerEmbedder struct {
	nc *nats.Conn
}

// NewSpeakerEmbedder подключается к NATS для запросов вектора голоса.
func NewSpeakerEmbedder(natsURL string) (*SpeakerEmbedder, error) {
	nc, err := nats.Connect(natsURL, nats.Name("nvr-backend-speaker"))
	if err != nil {
		return nil, err
	}
	return &SpeakerEmbedder{nc: nc}, nil
}

// Close закрывает соединение.
func (s *SpeakerEmbedder) Close() {
	if s != nil && s.nc != nil {
		s.nc.Close()
	}
}

type speakerRequest struct {
	// Audio — исходный файл в base64: wav, ogg, mp3 — что угодно, что
	// разбирает ffmpeg.
	Audio string `json:"audio"`
}

type speakerReply struct {
	Embedding []float32 `json:"embedding"`
	Model     string    `json:"model"`
	Duration  float64   `json:"duration"`
	// Метрики качества звука — указатели, потому что старый детектор их
	// не присылал: nil значит «не меряли», а не ноль. От нуля они должны
	// отличаться, иначе ворота качества сработали бы от отсутствующих
	// данных и отклонили бы валидные записи.
	DurationSec *float64 `json:"duration_sec"`
	Peak        *float64 `json:"peak"`
	RMS         *float64 `json:"rms"`
	ClipFrac    *float64 `json:"clip_frac"`
	Error       string   `json:"error"`
}

// VoiceEmbedding — итог: вектор говорящего и чем он посчитан.
type VoiceEmbedding struct {
	Vector   []float32
	Model    string
	Duration float64
	// Метрики качества по тем же сэмплам, что ушли в модель: по ним
	// вызывающий решает, годится ли запись в эталоны. Указатели — см.
	// speakerReply: nil = детектор метрик не прислал, ворот нет.
	DurationSec *float64
	Peak        *float64
	RMS         *float64
	ClipFrac    *float64
}

// Embed считает вектор говорящего по записанному звуку.
func (s *SpeakerEmbedder) Embed(ctx context.Context, audio []byte) (VoiceEmbedding, error) {
	if s == nil || s.nc == nil {
		return VoiceEmbedding{}, ErrSpeakerUnavailable
	}
	if len(audio) == 0 {
		return VoiceEmbedding{}, errors.New("пустой звук")
	}

	payload, err := json.Marshal(speakerRequest{
		Audio: base64.StdEncoding.EncodeToString(audio),
	})
	if err != nil {
		return VoiceEmbedding{}, err
	}

	// Декодирование ffmpeg'ом и прогон модели — секунды; зависший детектор
	// не должен держать запрос оператора минутами.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}

	msg, err := s.nc.RequestWithContext(ctx, SpeakerSubject, payload)
	if err != nil {
		return VoiceEmbedding{}, ErrSpeakerUnavailable
	}

	var reply speakerReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return VoiceEmbedding{}, ErrSpeakerUnavailable
	}
	if reply.Error != "" {
		return VoiceEmbedding{}, errors.New(reply.Error)
	}
	return VoiceEmbedding{
		Vector:      reply.Embedding,
		Model:       reply.Model,
		Duration:    reply.Duration,
		DurationSec: reply.DurationSec,
		Peak:        reply.Peak,
		RMS:         reply.RMS,
		ClipFrac:    reply.ClipFrac,
	}, nil
}
