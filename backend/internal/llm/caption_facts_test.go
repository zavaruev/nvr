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

	prompt := captionPromptFor(CaptionModeAll, facts)
	for _, want := range facts {
		if !strings.Contains(prompt, want) {
			t.Fatalf("в задании нет строки %q:\n%s", want, prompt)
		}
	}
	// Признаки должны идти до остальных требований: модель читает задание
	// сверху вниз и иначе успевает придумать своё описание машины.
	if strings.Index(prompt, facts[0]) > strings.Index(prompt, "1) Напиши по-русски") {
		t.Errorf("признаки стоят после требований к описанию:\n%s", prompt)
	}
	// Запрет спорить с признаками — главная часть задания.
	if !strings.Contains(prompt, "не спорь с ними") {
		t.Errorf("в задании нет запрета спорить с признаками:\n%s", prompt)
	}
	// Место под кадр должно быть заполнено: с «{{subject}}» модель получит
	// задание про какую-то переменную, а не про кадр.
	if strings.Contains(prompt, subjectMark) {
		t.Errorf("в задании осталась подстановка %q:\n%s", subjectMark, prompt)
	}
}

// Обычное задание не должно упоминать признаки: иначе модель начнёт искать
// машину там, где её нет. И номеров оно не спрашивает: режим описания
// возвращает пустой список номеров.
func TestCaptionPromptWithoutFacts(t *testing.T) {
	prompt := captionPromptFor(CaptionModeDescribe, nil)
	if strings.Contains(prompt, "признаки") {
		t.Error("в обычном задании появилось упоминание признаков")
	}
	if strings.Contains(prompt, "автомобильные номера") {
		t.Error("режим описания просит читать номера")
	}
}

// У модели должен быть законный способ сказать «описывать нечего»: без
// него она описывает темноту, и такое описание попадает в журнал.
func TestCaptionPromptHasNothingLine(t *testing.T) {
	for _, mode := range []CaptionMode{CaptionModeAll, CaptionModeDescribe} {
		if !strings.Contains(captionPromptFor(mode, nil), captionNothingLine) {
			t.Errorf("в задании режима %d нет выхода «описывать нечего»", mode)
		}
	}
	// Режиму номеров этот выход не нужен: там про номер и так сказано
	// «нечитаемый — верни пустой массив».
	if strings.Contains(captionPromptFor(CaptionModePlates, nil), captionNothingLine) {
		t.Error("режиму номеров добавлен выход про пустой кадр")
	}
}

// Замер скорости просит назвать число отдельно.
//
// Скорости в кадре не видно: без явной просьбы qwen2.5vl:7b пересказывает
// цвет и направление, а число пропускает — проверено на живом кадре.
func TestCaptionPromptWithSpeed(t *testing.T) {
	facts := []string{
		"замер по камере (проверенные данные):",
		"скорость автомобиля: 73 км/ч",
		"направление проезда: вперёд",
	}
	prompt := captionPromptFor(CaptionModeAll, facts)
	if !strings.Contains(prompt, "Скорость обязательно назови") {
		t.Fatalf("в задании нет просьбы назвать скорость:\n%s", prompt)
	}
	// А у обычных признаков машины такой просьбы быть не должно: там
	// скорости нет, и модель начала бы её выдумывать.
	plain := captionPromptFor(CaptionModeAll, []string{
		"признаки машины, определённые по номеру:",
		"цвет кузова: белый",
	})
	if strings.Contains(plain, "Скорость обязательно") {
		t.Errorf("просьба о скорости появилась без замера:\n%s", plain)
	}
}
