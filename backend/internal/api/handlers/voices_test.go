package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	natspkg "github.com/nvr/backend/internal/nats"
)

// fakeSpeaker — стаб расчёта вектора голоса: тесты ворот качества не
// должны зависеть от детектора и NATS, им нужны только метрики.
type fakeSpeaker struct {
	res natspkg.VoiceEmbedding
	err error
}

func (f fakeSpeaker) Embed(context.Context, []byte) (natspkg.VoiceEmbedding, error) {
	return f.res, f.err
}

func floatPtr(v float64) *float64 { return &v }

// TestVoiceAudioQualityError: ворота срабатывают только по присланным
// метрикам и по каждой своей причине отдельно — старый детектор без
// метрик пропускается целиком, иначе валидные записи отклонялись бы
// из-за отсутствующих данных.
func TestVoiceAudioQualityError(t *testing.T) {
	cases := []struct {
		name string
		res  natspkg.VoiceEmbedding
		want string
	}{
		{"без метрик пропускаем", natspkg.VoiceEmbedding{Vector: []float32{1}}, ""},
		{"хорошая запись", natspkg.VoiceEmbedding{
			DurationSec: floatPtr(2.5), Peak: floatPtr(0.5), ClipFrac: floatPtr(0.001)}, ""},
		{"короткая", natspkg.VoiceEmbedding{DurationSec: floatPtr(0.5)},
			"запись слишком короткая для отпечатка голоса"},
		{"тихая", natspkg.VoiceEmbedding{Peak: floatPtr(0.001)},
			"слишком тихая запись: говорите ближе к микрофону или громче"},
		{"клиппинг", natspkg.VoiceEmbedding{ClipFrac: floatPtr(0.05)},
			"много клиппинга: запись искажена"},
	}
	for _, tc := range cases {
		if got := voiceAudioQualityError(tc.res); got != tc.want {
			t.Errorf("%s: получено %q, ожидалось %q", tc.name, got, tc.want)
		}
	}
}

// TestCreateVoiceFromAudioRejectsShortRecording: ворота стоят в обработчике
// до записи в репозиторий — короткая запись получает 400 с именем причины
// в поле error, а репозиторий не вызывается (он здесь nil и упал бы).
func TestCreateVoiceFromAudioRejectsShortRecording(t *testing.T) {
	h := NewRecognitionHandler(nil).WithSpeaker(fakeSpeaker{res: natspkg.VoiceEmbedding{
		Vector:      []float32{1, 0, 0},
		DurationSec: floatPtr(0.5),
		Peak:        floatPtr(0.5),
		ClipFrac:    floatPtr(0),
	}})
	req := multipartRequest(t, "/api/v1/voices/from-audio", map[string]string{"name": "test"})
	w := httptest.NewRecorder()

	h.CreateVoiceFromAudio(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("короткая запись: получен код %d, ожидался 400: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("ответ не JSON: %v (%s)", err, w.Body.String())
	}
	if body.Error != "запись слишком короткая для отпечатка голоса" {
		t.Fatalf("причина %q, ожидалась про короткую запись", body.Error)
	}
	if strings.Contains(w.Body.String(), `"error":""`) {
		t.Fatal("ошибка должна лежать в поле error непустой")
	}
}
