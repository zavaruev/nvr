package llm

import (
	"strings"
	"testing"
)

// TestCaptionPromptWithFacts — задание с признаками машины.
//
// Проверяем то, из-за чего подпись становится бесполезной: признаки должны
// попасть в задание целиком, стоять до требования описать обстановку, и
// обычное задание не должно измениться.
func TestCaptionPromptWithFacts(t *testing.T) {
	facts := []string{
		"признаки машины, определённые по номеру:",
		"марка и модель: Infiniti JX35",
		"цвет кузова: белый",
	}

	prompt := captionPromptWithFacts(facts)
	for _, want := range facts {
		if !strings.Contains(prompt, want) {
			t.Fatalf("в задании нет строки %q:\n%s", want, prompt)
		}
	}
	// Признаки должны идти до остальных требований: модель читает задание
	// сверху вниз и иначе успевает придумать своё описание машины.
	if strings.Index(prompt, facts[0]) > strings.Index(prompt, "Добавь, что происходит") {
		t.Errorf("признаки стоят после требований к обстановке:\n%s", prompt)
	}
	// Запрет спорить с признаками — главная часть задания.
	if !strings.Contains(prompt, "не спорь с ними") {
		t.Errorf("в задании нет запрета спорить с признаками:\n%s", prompt)
	}
}

// Обычное задание не должно упоминать признаки: иначе модель начнёт искать
// машину там, где её нет.
func TestCaptionPromptWithoutFacts(t *testing.T) {
	if strings.Contains(captionPrompt, "признаки") {
		t.Error("в обычном задании появилось упоминание признаков")
	}
}
