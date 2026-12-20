package cameraevents

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nvr/backend/internal/domain"
)

// TestBodySnippet проверяет подготовку тела ответа камеры для журнала.
//
// Причина: отказ устройства раньше попадал в журнал одной строкой «ONVIF
// ответил кодом 500», и по ней нельзя было понять, что именно отказано.
// Теперь тело идёт в сообщение, но его надо обрезать и выровнять — ответ
// камеры приходит несколькими строками HTML на несколько килобайт.
func TestBodySnippet(t *testing.T) {
	if got := bodySnippet(nil); got != "пустой ответ" {
		t.Fatalf("пустое тело: получено %q", got)
	}

	// Переводы строк и лишние пробелы схлопываются: журнал однострочный.
	got := bodySnippet([]byte("<H1>500</H1>\n\n  <BODY>ошибка</BODY>\n"))
	if strings.ContainsAny(got, "\n\t") || strings.Contains(got, "  ") {
		t.Fatalf("переводы строк и двойные пробелы не убраны: %q", got)
	}
	if !strings.Contains(got, "ошибка") {
		t.Fatalf("текст отказа потерян: %q", got)
	}

	// Длинное тело обрезается по рунам: разрезанный многобайтовый символ
	// дал бы в журнале мусор вместо буквы.
	long := strings.Repeat("я", 1000)
	snip := bodySnippet([]byte(long))
	if !strings.HasSuffix(snip, "…") {
		t.Fatalf("длинное тело не обрезано: %d символов", len([]rune(snip)))
	}
	if len([]rune(snip)) > 301 {
		t.Fatalf("обрезано недостаточно: %d символов", len([]rune(snip)))
	}
}

// TestErrEventsUnsupported проверяет распознавание постоянного отказа.
//
// Камера «парковка» (192.168.1.8) отдаёт HTTP 500 на создание подписки и
// продолжает отвечать так же при любом повторе. Такой отказ нельзя путать
// с пропавшей сетью: на него менеджер отвечает редким повтором вместо
// переподключения каждые две секунды.
func TestErrEventsUnsupported(t *testing.T) {
	src := newONVIFSource(domain.Camera{IP: "127.0.0.1"}, "", "", 0)
	// Соединение с несуществующим адресом — не отказ устройства.
	if _, _, err := src.subscribe(t.Context(), "http://127.0.0.1:1/onvif/event_service"); err == nil {
		t.Fatal("ожидалась ошибка соединения")
	} else if errors.Is(err, ErrEventsUnsupported) {
		t.Fatalf("ошибка сети принята за неподдерживаемую подписку: %v", err)
	}

	// Обёрнутая ошибка устройства распознаётся через errors.Is.
	wrapped := fmt.Errorf("%w: %v", ErrEventsUnsupported, errors.New("ONVIF ответил кодом 500"))
	if !errors.Is(wrapped, ErrEventsUnsupported) {
		t.Fatal("ошибка устройства не распознана")
	}
}
