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

// FaceAnalyzeSubject — запрос «кадр → все лица с качеством».
//
// Отдельная тема от ai.face.embed: там возвращается один вектор самого
// крупного лица, а датасету нужны все лица с рамками и оценкой качества.
const FaceAnalyzeSubject = "ai.face.analyze"

// ErrFaceAnalyzerUnavailable — детектор не ответил или модель лиц не готова.
// Это НЕ то же самое, что «лица на кадре не найдены»: второе — обычный
// пустой список, первое — ошибка сервиса, которую надо показывать.
var ErrFaceAnalyzerUnavailable = errors.New("модель распознавания лиц недоступна")

// FaceAnalyzer запрашивает анализ кадра у детектора.
type FaceAnalyzer struct {
	nc *nats.Conn
}

// FaceAnalyzeTimeout — предел ожидания детектора. Без него один зависший
// инференс держал бы /recognize открытым неопределённо долго.
const FaceAnalyzeTimeout = 5 * time.Second

func withAnalyzeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, FaceAnalyzeTimeout)
}

func NewFaceAnalyzer(natsURL string) (*FaceAnalyzer, error) {
	nc, err := nats.Connect(natsURL, nats.Name("nvr-backend-face-analyzer"))
	if err != nil {
		return nil, err
	}
	return &FaceAnalyzer{nc: nc}, nil
}

func (a *FaceAnalyzer) Close() {
	if a != nil && a.nc != nil {
		a.nc.Close()
	}
}

type faceAnalyzeRequest struct {
	Image string `json:"image"`
}

// Analyze возвращает лица кадра. Пустой Faces при nil error означает
// «лица не найдены» — это нормальный результат, а не сбой.
func (a *FaceAnalyzer) Analyze(ctx context.Context, jpeg []byte) (domain.FaceAnalyzeReply, error) {
	if a == nil || a.nc == nil {
		return domain.FaceAnalyzeReply{}, ErrFaceAnalyzerUnavailable
	}
	if len(jpeg) == 0 {
		return domain.FaceAnalyzeReply{}, errors.New("пустой кадр")
	}
	payload, err := json.Marshal(faceAnalyzeRequest{Image: base64.StdEncoding.EncodeToString(jpeg)})
	if err != nil {
		return domain.FaceAnalyzeReply{}, err
	}
	callCtx, cancel := withAnalyzeTimeout(ctx)
	defer cancel()
	msg, err := a.nc.RequestWithContext(callCtx, FaceAnalyzeSubject, payload)
	if err != nil {
		return domain.FaceAnalyzeReply{}, ErrFaceAnalyzerUnavailable
	}
	var reply domain.FaceAnalyzeReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return domain.FaceAnalyzeReply{}, ErrFaceAnalyzerUnavailable
	}
	if reply.Error != "" || !reply.Available {
		return domain.FaceAnalyzeReply{}, ErrFaceAnalyzerUnavailable
	}
	return reply, nil
}
