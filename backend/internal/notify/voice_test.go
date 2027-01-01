package notify

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

// тихийWAV собирает WAV 16 кГц моно: полсекунды тона 440 Гц.
//
// Тон, а не тишина: кодировщик Opus на полной тишине может вернуть пустой
// поток, и тест ругался бы на исправный код.
func тихийWAV() []byte {
	const sampleRate = 16000
	const seconds = 0.5
	n := int(sampleRate * seconds)

	var data bytes.Buffer
	for i := 0; i < n; i++ {
		// Простая синусоида целочисленным счётом: math.Sin тут не нужен.
		v := int16(4000 * ((i*440*2/100)%1000/500.0 - 1.0))
		binary.Write(&data, binary.LittleEndian, v)
	}

	var wav bytes.Buffer
	pcm := data.Bytes()
	wav.WriteString("RIFF")
	binary.Write(&wav, binary.LittleEndian, uint32(36+len(pcm)))
	wav.WriteString("WAVEfmt ")
	binary.Write(&wav, binary.LittleEndian, uint32(16))
	binary.Write(&wav, binary.LittleEndian, uint16(1))          // PCM
	binary.Write(&wav, binary.LittleEndian, uint16(1))          // моно
	binary.Write(&wav, binary.LittleEndian, uint32(sampleRate)) // частота
	binary.Write(&wav, binary.LittleEndian, uint32(sampleRate*2))
	binary.Write(&wav, binary.LittleEndian, uint16(2))
	binary.Write(&wav, binary.LittleEndian, uint16(16))
	wav.WriteString("data")
	binary.Write(&wav, binary.LittleEndian, uint32(len(pcm)))
	wav.Write(pcm)
	return wav.Bytes()
}

// Звук фразы перекодируется в OGG/Opus: только такой контейнер Telegram
// принимает в sendVoice.
func TestVoiceOGG(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg не установлен: перекодирование проверяется только там, где он есть")
	}
	ogg, err := voiceOGG(тихийWAV())
	if err != nil {
		t.Fatalf("перекодирование не удалось: %v", err)
	}
	if len(ogg) < 100 {
		t.Fatalf("голосовое подозрительно маленькое: %d байт", len(ogg))
	}
	if !bytes.HasPrefix(ogg, []byte("OggS")) {
		t.Fatalf("на выходе не OGG: % x", ogg[:4])
	}
	if _, err := voiceOGG(nil); err == nil {
		t.Error("пустой звук должен быть ошибкой")
	}
}

// Голосовое уходит в sendVoice с подписью и кнопкой: оператор должен
// попасть в нужную минуту архива, а не искать её вручную.
func TestTelegramVoiceWithButton(t *testing.T) {
	var (
		path     string
		bodyText string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		bodyText = string(raw)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
	}))
	t.Cleanup(srv.Close)

	old := apiBase
	apiBase = srv.URL
	t.Cleanup(func() { apiBase = old })

	client, err := NewTelegram("direct", "")
	if err != nil {
		t.Fatalf("клиент не создан: %v", err)
	}
	btn := &LinkButton{Text: "Открыть в архиве", URL: "http://nvr.local/recordings?t=1"}
	if err := client.SendVoiceWithButton(context.Background(), "123:AA", "-100",
		[]byte("OggS fake"), "кухня: иван иди спать", btn); err != nil {
		t.Fatalf("голосовое не отправлено: %v", err)
	}
	if !strings.HasSuffix(path, "/sendVoice") {
		t.Fatalf("запрос ушёл на %q, ожидался sendVoice", path)
	}
	if !strings.Contains(bodyText, "name=\"voice\"") {
		t.Error("в запросе нет поля voice")
	}
	if !strings.Contains(bodyText, "reply_markup") {
		t.Error("кнопка «Открыть в архиве» не передана")
	}
	if !strings.Contains(bodyText, "HTML") {
		t.Error("подпись без parse_mode HTML: разметка показалась бы тегами")
	}
}
