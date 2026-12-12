package service

import "testing"

// Шаблон фразы: имя из события, запасное слово и чистка пустых подстановок.
func TestRenderSpeakTextFallback(t *testing.T) {
	cases := []struct {
		name string
		tpl  string
		vars map[string]string
		want string
	}{
		{
			name: "имя есть",
			tpl:  "Добро пожаловать, {name|гость}",
			vars: map[string]string{"name": "Катя"},
			want: "Добро пожаловать, Катя",
		},
		{
			name: "имени нет — запасное слово",
			tpl:  "Добро пожаловать, {name|гость}",
			vars: map[string]string{"name": ""},
			want: "Добро пожаловать, гость",
		},
		{
			name: "без запасного слова подстановка исчезает",
			tpl:  "Добро пожаловать, {name}",
			vars: map[string]string{"name": ""},
			want: "Добро пожаловать,",
		},
		{
			name: "код карты",
			tpl:  "{name} ({card})",
			vars: map[string]string{"name": "Катя", "card": "5:1234"},
			want: "Катя (5:1234)",
		},
	}
	for _, c := range cases {
		if got := RenderSpeakText(c.tpl, c.vars); got != c.want {
			t.Errorf("%s: получено %q, ожидалось %q", c.name, got, c.want)
		}
	}
}
