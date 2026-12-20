package nats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/nats-io/nats.go"
)

// FaceEmbedderSubject — тема запроса «снимок → вектор лица».
//
// Модель распознавания (InsightFace) живёт в контейнере детектора: там
// веса и torch. Бэкенду вектор нужен, когда оператор называет лицо,
// которое система видела раньше: событие сохранено, а вектор в базе не
// лежит (событие пришло до появления таблицы event_faces или детектор
// прислал кадр без пробы).
const FaceEmbedderSubject = "ai.face.embed"

// ErrFaceEmbedderUnavailable — модель лиц не готова или детектор не отвечает.
var ErrFaceEmbedderUnavailable = errors.New("модель распознавания лиц недоступна")

// FaceEmbedder считает вектор лица по снимку через детектор.
type FaceEmbedder struct {
	nc *nats.Conn
}

// NewFaceEmbedder подключается к NATS для запросов «снимок → вектор».
func NewFaceEmbedder(natsURL string) (*FaceEmbedder, error) {
	nc, err := nats.Connect(natsURL, nats.Name("nvr-backend-face-embedder"))
	if err != nil {
		return nil, err
	}
	return &FaceEmbedder{nc: nc}, nil
}

// Close закрывает соединение.
func (e *FaceEmbedder) Close() {
	if e != nil && e.nc != nil {
		e.nc.Close()
	}
}

type faceEmbedRequest struct {
	// Image — JPEG в base64: бинарные данные в JSON проще отлаживать,
	// чем отдельный формат сообщения, а снимки небольшие.
	Image string `json:"image"`
}

type faceEmbedReply struct {
	Vector []float32 `json:"vector"`
	Dim    int       `json:"dim"`
	Error  string    `json:"error"`
	// Found — лицо на снимке не нашлось. Это не ошибка: кадр мог быть
	// без лица (снимок события — весь кадр, а не вырез лица).
	Found bool `json:"found"`
	// Crop — вырезанное лицо в base64 (JPEG). Сохраняется эталоном в
	// справочнике вместо кадра целиком. Может быть пустым: детектор старой
	// версии этого поля не шлёт.
	Crop string `json:"crop"`
}

// EmbedFace возвращает вектор лица и вырезанный снимок лица с указанного кадра.
//
// Пустой вектор без ошибки означает «лица на снимке нет». Кроп может быть nil
// и при найденном лице: старый детектор его не присылает, и это не повод
// терять вектор.
func (e *FaceEmbedder) EmbedFace(ctx context.Context, jpeg []byte) ([]float32, []byte, error) {
	if e == nil || e.nc == nil {
		return nil, nil, ErrFaceEmbedderUnavailable
	}
	if len(jpeg) == 0 {
		return nil, nil, nil
	}

	payload, err := json.Marshal(faceEmbedRequest{Image: base64.StdEncoding.EncodeToString(jpeg)})
	if err != nil {
		return nil, nil, err
	}
	msg, err := e.nc.RequestWithContext(ctx, FaceEmbedderSubject, payload)
	if err != nil {
		return nil, nil, ErrFaceEmbedderUnavailable
	}

	var reply faceEmbedReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return nil, nil, ErrFaceEmbedderUnavailable
	}
	if reply.Error != "" {
		return nil, nil, errors.New(reply.Error)
	}
	if !reply.Found || len(reply.Vector) == 0 {
		return nil, nil, nil
	}
	var crop []byte
	if reply.Crop != "" {
		if data, decErr := base64.StdEncoding.DecodeString(reply.Crop); decErr == nil {
			crop = data
		}
	}
	return reply.Vector, crop, nil
}
