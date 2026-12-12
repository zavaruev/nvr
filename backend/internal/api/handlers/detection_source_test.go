package handlers

import (
	"testing"

	"github.com/nvr/backend/internal/domain"
)

// TestValidateDetectSource проверяет проверку источника кадров.
//
// Основной поток в разы дороже по процессору и памяти, поэтому опечатка в
// значении не должна молча включать худший режим: сервер обязан ответить
// ошибкой, а не принять «main_stream» за «main».
func TestValidateDetectSource(t *testing.T) {
	cases := map[string]bool{
		"auto": true, "sub": true, "main": true,
		"": false, "SUB": false, "main_stream": false, "both": false,
	}
	for value, want := range cases {
		v := value
		req := domain.UpdateDetectionSettingsRequest{DetectSource: &v}
		ok := validateDetectionSettings(&req) == nil
		if ok != want {
			t.Fatalf("detect_source=%q: ожидали valid=%v, получили %v", value, want, ok)
		}
	}
}

// TestValidateDetectSourceNil — отсутствие поля означает «не менять»,
// а не «неверное значение».
func TestValidateDetectSourceNil(t *testing.T) {
	req := domain.UpdateDetectionSettingsRequest{}
	if err := validateDetectionSettings(&req); err != nil {
		t.Fatalf("пустой запрос должен проходить проверку, получено: %v", err)
	}
}
