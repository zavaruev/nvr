package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRenderSpeakText(t *testing.T) {
	cases := []struct {
		name string
		tpl  string
		vars map[string]string
		want string
	}{
		{
			name: "подставляет название камеры",
			tpl:  "Внимание, камера {camera}",
			vars: map[string]string{"camera": "Кухня"},
			want: "Внимание, камера Кухня",
		},
		{
			name: "неизвестная подстановка убирается, а не остаётся в речи",
			tpl:  "Прошёл {object} у {camera}",
			vars: map[string]string{"camera": "Ворота"},
			want: "Прошёл у Ворота",
		},
		{
			name: "пустая подстановка не оставляет двойных пробелов",
			tpl:  "Внимание,  камера  {camera}",
			vars: map[string]string{"camera": ""},
			want: "Внимание, камера",
		},
		{
			name: "пустой шаблон — пустая фраза",
			tpl:  "",
			vars: map[string]string{"camera": "Кухня"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RenderSpeakText(tc.tpl, tc.vars); got != tc.want {
				t.Fatalf("RenderSpeakText(%q) = %q, ожидалось %q", tc.tpl, got, tc.want)
			}
		})
	}
}

type fakeSynth struct {
	calls atomic.Int32
	err   error
	audio []byte
}

func (f *fakeSynth) Speak(_ context.Context, _, _ string) ([]byte, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return f.audio, nil
}

// Ручная озвучка синтезирует ДО ответа: ошибка синтеза возвращается
// оператору, а не только пишется в журнал после 202.
func TestSpeakReturnsSynthesisError(t *testing.T) {
	synth := &fakeSynth{err: errors.New("голос не подходит языку en")}
	svc := NewSpeakService(synth, nil)
	camID := uuid.New()

	_, err := svc.Speak(context.Background(), camID, "This area is guarded", "baya")
	if err == nil {
		t.Fatal("ожидалась ошибка синтеза из Speak, очередь при этом остаться пустой не может без ошибки")
	}
	svc.mu.Lock()
	queued := 0
	if q := svc.queues[camID]; q != nil {
		queued = len(q.items)
	}
	svc.mu.Unlock()
	if queued != 0 {
		t.Fatalf("при ошибке синтеза фраза не должна попадать в очередь, items=%d", queued)
	}
}

// Успешный синтез в Speak делается один раз: drain проигрывает
// готовый файл, а не синтезирует второй раз.
func TestSpeakPreSynthesizesOnce(t *testing.T) {
	synth := &fakeSynth{audio: []byte("RIFF-fake-wav")}
	svc := NewSpeakService(synth, nil).
		WithCameraURL(func(uuid.UUID) string { return "" })
	camID := uuid.New()

	res, err := svc.Speak(context.Background(), camID, "Территория под охраной", "baya")
	if err != nil {
		t.Fatalf("Speak: %v", err)
	}
	if res.Queued < 1 || res.Seconds <= 0 {
		t.Fatalf("result = %+v", res)
	}
	// Даём drain дойти до камеры (пустой адрес — быстрый отказ без синтеза).
	time.Sleep(200 * time.Millisecond)
	if got := synth.calls.Load(); got != 1 {
		t.Fatalf("синтезатор вызван %d раз, ожидался ровно 1 (предсинтез в Speak)", got)
	}
}

func TestSniffAudioFormat(t *testing.T) {
	if f, err := sniffAudioFormat([]byte("RIFF....")); err != nil || f != "wav" {
		t.Fatalf("RIFF: format=%q err=%v", f, err)
	}
	if f, err := sniffAudioFormat([]byte("OggS....")); err != nil || f != "ogg" {
		t.Fatalf("OggS: format=%q err=%v", f, err)
	}
	if _, err := sniffAudioFormat([]byte("<html>not audio</html>")); err == nil {
		t.Fatal("чужой контейнер должен отклоняться, а не уходить в ffmpeg")
	}
}

// Список голосов зависит от активного синтезатора: детекторный путь
// знает только русские голоса, обещать английские там нельзя.
func TestVoicesFollowSynthesizer(t *testing.T) {
	detectorSvc := NewSpeakService(&fakeSynth{}, nil)
	for _, v := range detectorSvc.Voices() {
		if v.Lang != "" && v.Lang != "ru" {
			t.Fatalf("детекторный список содержит голос языка %s (%s)", v.Lang, v.Value)
		}
	}
	extSvc := NewSpeakService(NewHTTPTTS("http://127.0.0.1:5053"), nil)
	foundEN := false
	for _, v := range extSvc.Voices() {
		if v.Value == "en_1" {
			foundEN = true
		}
	}
	if !foundEN {
		t.Fatal("внешний синтезатор должен отдавать мультиязычный каталог")
	}
}

func TestSpeakQueueLimits(t *testing.T) {
	// Сервис без синтеза и без звука: проверяем только отказы, которые
	// должен вернуть HTTP до постановки в очередь. Ошибка «нет динамика»
	// здесь важнее прочих: по ней интерфейс прячет кнопку.
	svc := NewSpeakService(nil, nil)
	if svc.Available() {
		t.Fatal("без синтеза озвучка не должна считаться доступной")
	}
	if _, err := svc.Speak(t.Context(), uuid.Nil, "проверка", ""); err == nil {
		t.Fatal("ожидалась ошибка: синтез не настроен")
	}
}
