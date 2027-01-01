package notify

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// voiceOGG перекодирует WAV в OGG/Opus для голосового сообщения.
//
// Детектор отдаёт звук фразы в WAV (16 кГц моно): его играет плеер в
// журнале звуков, и он же лежит в хранилище. Telegram принимает в
// sendVoice только OGG/Opus, а MAX — файлом. Поэтому перед отправкой звук
// перекодируется ffmpeg (он уже в образе бэкенда: им же берётся кадр из
// HLS-потока, когда камера не отдаёт JPEG).
//
// Битрейт низкий (24 кбит/с, режим voip) нарочно: это речь с камеры, а не
// музыка, а голосовое должно весить десятки килобайт, а не мегабайт.
func voiceOGG(wav []byte) ([]byte, error) {
	if len(wav) == 0 {
		return nil, fmt.Errorf("пустой звук")
	}

	// -f wav указан явно: на входе труба, и ffmpeg иначе не догадается о
	// формате по имени файла.
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "wav", "-i", "pipe:0",
		"-ac", "1", "-ar", "16000",
		"-c:a", "libopus", "-b:a", "24k", "-application", "voip",
		"-f", "ogg", "pipe:1")
	cmd.Stdin = bytes.NewReader(wav)

	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(errBuf.String()))
	}
	if out.Len() == 0 {
		return nil, fmt.Errorf("ffmpeg вернул пустой звук")
	}
	return out.Bytes(), nil
}
