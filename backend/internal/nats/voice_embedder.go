package nats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nvr/backend/internal/domain"
)

// VoiceEmbedSubject -- запрос «звук -> вектор говорящего».
//
// Считает его ai-detector: там уже живёт CAMPPlus (переехал из speaker-id),
// есть torch и видеокарта. Бэкенду нужен только вектор -- сравнение с
// картотекой он делает сам, у него для этого есть база.
const VoiceEmbedSubject = "ai.voice.embed"

// ErrVoiceEmbedderUnavailable -- детектор не ответил или модель не готова.
// Это не то же самое, что «речь не разобрать»: второе приходит как ошибка
// в ответе и тоже означает сбой, а не пустую галерею.
var ErrVoiceEmbedderUnavailable = errors.New("голосовая модель недоступна")

// VoiceEmbedTimeout -- предел ожидания детектора: один зависший инференс
// не должен держать запрос API открытым неопределённо долго.
const VoiceEmbedTimeout = 5 * time.Second

// VoiceEmbedder запрашивает вектор голоса у детектора.
type VoiceEmbedder struct {
	nc *nats.Conn
}

func NewVoiceEmbedder(natsURL string) (*VoiceEmbedder, error) {
	nc, err := nats.Connect(natsURL, nats.Name("nvr-backend-voice-embedder"))
	if err != nil {
		return nil, err
	}
	return &VoiceEmbedder{nc: nc}, nil
}

func (e *VoiceEmbedder) Close() {
	if e != nil && e.nc != nil {
		e.nc.Close()
	}
}

type voiceEmbedRequest struct {
	Audio      string `json:"audio"`
	PCM16      bool   `json:"pcm16,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
}

// Embed возвращает L2-нормализованный вектор голоса и качество записи.
//
// raw -- готовый аудиоконтейнер (Ogg/Opus, WAV, WebM) либо сырой PCM s16le,
// если pcm16=true. Пустой вектор при nil ошибке невозможен: детектор либо
// отдаёт вектор, либо ошибку -- «не понял звук» не должно выглядеть как
// «человек ни с кем не похож».
func (e *VoiceEmbedder) Embed(ctx context.Context, raw []byte, pcm16 bool, sampleRate int) (domain.VoiceEmbedReply, error) {
	if e == nil || e.nc == nil {
		return domain.VoiceEmbedReply{}, ErrVoiceEmbedderUnavailable
	}
	if len(raw) == 0 {
		return domain.VoiceEmbedReply{}, errors.New("пустой звук")
	}
	payload, err := json.Marshal(voiceEmbedRequest{
		Audio:      base64.StdEncoding.EncodeToString(raw),
		PCM16:      pcm16,
		SampleRate: sampleRate,
	})
	if err != nil {
		return domain.VoiceEmbedReply{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, VoiceEmbedTimeout)
	defer cancel()
	msg, err := e.nc.RequestWithContext(callCtx, VoiceEmbedSubject, payload)
	if err != nil {
		return domain.VoiceEmbedReply{}, ErrVoiceEmbedderUnavailable
	}
	var reply domain.VoiceEmbedReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return domain.VoiceEmbedReply{}, ErrVoiceEmbedderUnavailable
	}
	if reply.Error != "" || !reply.Available {
		return domain.VoiceEmbedReply{}, ErrVoiceEmbedderUnavailable
	}
	if len(reply.Vector) == 0 {
		return domain.VoiceEmbedReply{}, errors.New("детектор вернул пустой вектор голоса")
	}
	return reply, nil
}
