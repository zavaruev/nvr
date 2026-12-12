package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Внешний сервис silero-tts отдаёт файл по OpenAI-контракту
// /v1/audio/speech. Синтезатор обязан пробрасывать тело запроса как
// есть (input/voice/response_format) и не превращать ошибки сервиса
// в пустой звук: именно так озвучка на камере молчала вместо того,
// чтобы показать причину в журнале.
func TestHTTPTTSReturnsAudioAndSendsContractBody(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write([]byte("RIFF-fake-wav"))
	}))
	defer srv.Close()

	tts := NewHTTPTTS(srv.URL)
	audio, err := tts.Speak(context.Background(), "Территория под охраной", "baya")
	if err != nil {
		t.Fatalf("Speak: %v", err)
	}
	if string(audio) != "RIFF-fake-wav" {
		t.Fatalf("audio = %q, want RIFF-fake-wav", audio)
	}
	if gotPath != "/v1/audio/speech" {
		t.Fatalf("path = %q, want /v1/audio/speech", gotPath)
	}
	if gotBody["input"] != "Территория под охраной" || gotBody["voice"] != "baya" || gotBody["response_format"] != "wav" {
		t.Fatalf("body = %v", gotBody)
	}
}

// Голосовым сообщениям Telegram нужен именно OGG/Opus. Формат задаётся
// на конструкторе: бот получает ogg, озвучка камер — wav, и оба пути
// ходят в один и тот же внешний сервис.
func TestHTTPTTSOggFormatIsRequested(t *testing.T) {
	var gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		gotFormat, _ = req["response_format"].(string)
		_, _ = w.Write([]byte("OggS-fake"))
	}))
	defer srv.Close()

	audio, err := NewHTTPTTS(srv.URL).WithFormat("ogg").Speak(context.Background(), "Проверка связи", "aidar")
	if err != nil {
		t.Fatalf("Speak: %v", err)
	}
	if string(audio) != "OggS-fake" {
		t.Fatalf("audio = %q, want OggS-fake", audio)
	}
	if gotFormat != "ogg" {
		t.Fatalf("response_format = %q, want ogg", gotFormat)
	}
}

func TestHTTPTTSNon200IsLoudError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("silero boom"))
	}))
	defer srv.Close()

	tts := NewHTTPTTS(srv.URL)
	_, err := tts.Speak(context.Background(), "This area is guarded", "baya")
	if err == nil {
		t.Fatal("expected error on HTTP 500, got nil (молчаливая подмена ошибкой)")
	}
	if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "silero boom") {
		t.Fatalf("error should carry status and detail, got: %v", err)
	}
}

func TestHTTPTTSEmptyBodyIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
	}))
	defer srv.Close()

	tts := NewHTTPTTS(srv.URL)
	_, err := tts.Speak(context.Background(), "Территория под охраной", "")
	if err == nil {
		t.Fatal("expected error on empty audio, got nil")
	}
}
