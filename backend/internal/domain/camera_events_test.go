package domain

import "testing"

func TestCameraEventsFromSettingsDefaults(t *testing.T) {
	s := CameraEventsFromSettings(nil)
	if s.Enabled {
		t.Fatal("без настроек приём событий должен быть выключен")
	}
	if s.Source != "auto" || !s.Motion || !s.Objects {
		t.Fatalf("неверные значения по умолчанию: %+v", s)
	}
	if s.MinIntervalSec != 10 {
		t.Fatalf("интервал по умолчанию = %d, ожидался 10", s.MinIntervalSec)
	}
	// Порог по умолчанию — половина: ниже него ночная бортовая детекция
	// выдаёт в основном шум матрицы.
	if s.MinConfidence != 0.5 {
		t.Fatalf("порог по умолчанию = %v, ожидался 0.5", s.MinConfidence)
	}
}

func TestCameraEventsFromSettingsMap(t *testing.T) {
	s := CameraEventsFromSettings(map[string]any{
		CameraEventsKey: map[string]any{
			"enabled":          true,
			"source":           "Hikvision",
			"motion":           false,
			"objects":          true,
			"min_interval_sec": float64(3),
			"min_confidence":   float64(0.65),
		},
	})
	if !s.Enabled || s.Source != "hikvision" || s.Motion || !s.Objects || s.MinIntervalSec != 3 {
		t.Fatalf("настройки разобраны неверно: %+v", s)
	}
	if s.MinConfidence != 0.65 {
		t.Fatalf("порог = %v, ожидался 0.65", s.MinConfidence)
	}
}

// Явный ноль — это «не фильтровать», а не «значение по умолчанию»:
// иначе на новой камере нельзя было бы посмотреть, что она присылает.
func TestCameraEventsExplicitZeroThreshold(t *testing.T) {
	s := CameraEventsFromSettings(map[string]any{
		CameraEventsKey: map[string]any{
			"enabled":        true,
			"min_confidence": float64(0),
		},
	})
	if s.MinConfidence != 0 {
		t.Fatalf("порог = %v, ожидался 0", s.MinConfidence)
	}
}

func TestValidateCameraEventsSettings(t *testing.T) {
	if err := ValidateCameraEventsSettings(NormalizeCameraEventsSettings(CameraEventsSettings{Source: "onnvif"})); err == nil {
		t.Fatal("неизвестный источник должен отклоняться")
	}
	if err := ValidateCameraEventsSettings(NormalizeCameraEventsSettings(CameraEventsSettings{Source: "openipc"})); err != nil {
		t.Fatalf("openipc должен быть допустим: %v", err)
	}
	for _, badPort := range []int{-1, 65536, 70000} {
		if err := ValidateCameraEventsSettings(NormalizeCameraEventsSettings(CameraEventsSettings{Port: badPort})); err == nil {
			t.Fatalf("порт %d должен отклоняться проверкой", badPort)
		}
	}
	if err := ValidateCameraEventsSettings(NormalizeCameraEventsSettings(CameraEventsSettings{Port: 11080})); err != nil {
		t.Fatalf("порт 11080 должен быть допустим: %v", err)
	}
}

func TestCameraEventsFromSettingsPort(t *testing.T) {
	def := CameraEventsFromSettings(nil)
	if def.Port != 0 {
		t.Fatalf("порт по умолчанию = %d, ожидался 0", def.Port)
	}

	s := CameraEventsFromSettings(map[string]any{
		CameraEventsKey: map[string]any{
			"enabled": true,
			"port":    float64(11080),
		},
	})
	if s.Port != 11080 {
		t.Fatalf("порт из настроек = %d, ожидался 11080", s.Port)
	}
}
