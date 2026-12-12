package domain

import "testing"

// Голос бота теперь может быть мультиязычным (внешний silero-tts):
// нормализация обязана пропускать новые id и пустой голос (дефолт
// языка выберет синтезатор), но по-прежнему приводить мусор к aidar.
func TestTelegramBotSettingsNormalizeVoice(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"aidar", "aidar"},
		{"en_1", "en_1"},
		{"ko_kss", "ko_kss"},
		{"zh_huayan", "zh_huayan"},
		{"random", "random"},
		{"", ""},
		{"nosuchvoice", "aidar"},
	}
	for _, tc := range cases {
		s := DefaultTelegramBotSettings()
		s.Voice = tc.in
		s.Normalize()
		if s.Voice != tc.want {
			t.Errorf("Normalize(%q) voice = %q, want %q", tc.in, s.Voice, tc.want)
		}
	}
}
