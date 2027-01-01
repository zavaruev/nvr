package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// captionCall — запрос к зрячей модели, каким его видит сервер.
type captionCall struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
}

// captionServer принимает один запрос с картинкой и отвечает заданным
// текстом, складывая разобранный запрос в call.
func captionServer(t *testing.T, answer string, call *captionCall) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(call); err != nil {
			t.Errorf("не удалось разобрать запрос: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{"content": answer},
			}},
		})
	}))
}

// Кадр уходит с системной ролью и картинкой: системная роль держит модель
// в JSON, без неё ответ приходит то объектом, то прозой.
func TestCaptionRequestHasSystemRoleAndImage(t *testing.T) {
	var call captionCall
	server := captionServer(t, `{"description": "Белый автомобиль у забора.", "plates": []}`, &call)
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Timeout: 5 * time.Second})
	res, err := client.CaptionFrame(context.Background(), encodeTestJPEG(t, 640, 360), "vlm", nil, CaptionModeDescribe)
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if res.Description != "Белый автомобиль у забора." {
		t.Errorf("описание: %q", res.Description)
	}

	if len(call.Messages) != 2 {
		t.Fatalf("сообщений %d, ожидались два (системное и с кадром)", len(call.Messages))
	}
	if call.Messages[0].Role != "system" {
		t.Errorf("первое сообщение — %q, ожидалась системная роль", call.Messages[0].Role)
	}
	var system string
	if err := json.Unmarshal(call.Messages[0].Content, &system); err != nil {
		t.Fatalf("системное сообщение не строка: %v", err)
	}
	if system != captionSystemPrompt {
		t.Errorf("системная роль: %q", system)
	}

	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(call.Messages[1].Content, &parts); err != nil {
		t.Fatalf("содержимое запроса не разобрать: %v", err)
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[1].Type != "image_url" {
		t.Fatalf("ожидались текст и картинка, получено %d частей", len(parts))
	}
	if !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/jpeg;base64,") {
		t.Errorf("картинка не в data-URI: %q", parts[1].ImageURL.URL[:40])
	}
	// Без признаков задание — режим описания: номера с такого кадра не
	// спрашивают.
	if strings.Contains(parts[0].Text, "автомобильные номера") {
		t.Errorf("в обычном задании появился вопрос про номера:\n%s", parts[0].Text)
	}
}

// С признаками задание спрашивает и номера: признаки приходят только у
// машины, и номер с такого кадра имеет смысл.
func TestCaptionRequestWithFactsAsksPlates(t *testing.T) {
	var call captionCall
	server := captionServer(t, `{"description": "Белый Kia Rio едет вперёд.", "plates": ["[]"]}`, &call)
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Timeout: 5 * time.Second})
	facts := []string{"признаки машины, определённые по номеру:", "цвет кузова: белый"}
	res, err := client.CaptionFrame(context.Background(), encodeTestJPEG(t, 640, 360), "vlm", facts, CaptionModeAll)
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	// «[]» в списке номеров — не номер.
	if len(res.Plates) != 0 {
		t.Errorf("номера: %v", res.Plates)
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(call.Messages[1].Content, &parts); err != nil || len(parts) == 0 {
		t.Fatalf("не удалось прочитать текст задания: %v", err)
	}
	if !strings.Contains(parts[0].Text, "автомобильные номера") {
		t.Errorf("задание с признаками не спрашивает номера:\n%s", parts[0].Text)
	}
	if !strings.Contains(parts[0].Text, "цвет кузова: белый") {
		t.Errorf("признаки не попали в задание:\n%s", parts[0].Text)
	}
}

// Пустое описание — не ошибка: так модель говорит «описывать нечего».
func TestCaptionFrameEmptyDescriptionIsNotError(t *testing.T) {
	var call captionCall
	server := captionServer(t, `{"description": "", "plates": []}`, &call)
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Timeout: 5 * time.Second})
	res, err := client.CaptionFrame(context.Background(), encodeTestJPEG(t, 320, 180), "vlm", nil, CaptionModeDescribe)
	if err != nil {
		t.Fatalf("пустое описание вернулось ошибкой: %v", err)
	}
	if res.Description != "" {
		t.Errorf("описание: %q", res.Description)
	}
}

// Молчание модели — ошибка: пустой ответ означает, что модель не ответила,
// а не что на кадре пусто.
func TestCaptionFrameEmptyAnswerIsError(t *testing.T) {
	var call captionCall
	server := captionServer(t, "   ", &call)
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Timeout: 5 * time.Second})
	if _, err := client.CaptionFrame(context.Background(), encodeTestJPEG(t, 320, 180), "vlm", nil, CaptionModeDescribe); err == nil {
		t.Fatal("ожидалась ошибка на пустом ответе модели")
	}
}
