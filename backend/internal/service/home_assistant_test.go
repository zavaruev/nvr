package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Действие «Home Assistant» превращается в вызов службы HA: имя службы
// зависит от домена сущности. Ошибка здесь — молча не открывшиеся ворота.
func TestHomeAssistantServiceFor(t *testing.T) {
	cases := []struct {
		entity, action      string
		wantDomain, wantSvc string
		wantErr             bool
	}{
		// Реле ворот ESPHome — основной случай: включить / выключить / дёрнуть.
		{"switch.door_open_4", "turn_on", "switch", "turn_on", false},
		{"switch.door_open_4", "turn_off", "switch", "turn_off", false},
		{"switch.door_open_4", "toggle", "switch", "toggle", false},
		{"switch.door_open_4", "", "switch", "turn_on", false},
		// Ворота (cover): «открыть» — это open_cover, а не turn_on.
		{"cover.vorota", "open", "cover", "open_cover", false},
		{"cover.vorota", "close", "cover", "close_cover", false},
		{"cover.vorota", "stop", "cover", "stop_cover", false},
		// Кнопка двери нашей интеграции — press, сценарий — turn_on.
		{"button.z5r_web_bt_vkhod_otkryt_dver", "press", "button", "press", false},
		{"button.z5r_web_bt_vkhod_otkryt_dver", "turn_on", "button", "press", false},
		{"script.vorota_video", "run", "script", "turn_on", false},
		{"scene.uhod", "run", "scene", "turn_on", false},
		{"light.vorota_podsvetka", "turn_on", "light", "turn_on", false},
		// Ошибки: чужой домен, неподходящее действие, кривой entity_id.
		{"sensor.temperatura", "turn_on", "", "", true},
		{"switch.door_open_4", "open", "", "", true},
		{"button.door", "toggle", "", "", true},
		{"bogus", "turn_on", "", "", true},
		{"", "turn_on", "", "", true},
	}
	for _, c := range cases {
		domainName, svc, err := homeAssistantServiceFor(c.entity, c.action)
		if (err != nil) != c.wantErr {
			t.Errorf("homeAssistantServiceFor(%q, %q): err=%v, ожидалась ошибка=%v",
				c.entity, c.action, err, c.wantErr)
			continue
		}
		if c.wantErr {
			continue
		}
		if domainName != c.wantDomain || svc != c.wantSvc {
			t.Errorf("homeAssistantServiceFor(%q, %q) = %s.%s, ожидалось %s.%s",
				c.entity, c.action, domainName, svc, c.wantDomain, c.wantSvc)
		}
	}
}

// Без настроенного адреса и токена служба не пытается ходить в сеть, а
// отвечает понятной ошибкой: сценарий, который «сработал», но ничего не
// открыл, должен быть виден в журнале.
func TestHomeAssistantCallNotConfigured(t *testing.T) {
	s := NewHomeAssistantService(nil)
	if err := s.CallService(context.Background(), "switch.door_open_4", "turn_on"); err == nil {
		t.Fatal("без настроек вызов должен возвращать ошибку")
	}
}

// Правило с действием Home Assistant выполняется движком: сущность и
// действие передаются в исполнитель.
func TestSecurityRuleHomeAssistantAction(t *testing.T) {
	e := acsTestEngine(t)
	called := make(chan string, 1)
	e.haCall = func(_ context.Context, entityID, action string) error {
		called <- entityID + "|" + action
		return nil
	}

	rule := domain.SecurityRule{
		ID:   uuid.New(),
		Name: "Белая машина 217 → ворота",
		Actions: domain.SecurityActions{
			HomeAssistant: &domain.SecurityHomeAssistantAction{
				EntityID: "switch.door_open_4",
				Action:   "turn_on",
			},
		},
	}
	e.apply(context.Background(), rule, ruleEvent{
		ObjectClass: "plate", PlateText: "A123BC217", Time: time.Now(),
	})

	select {
	case got := <-called:
		if got != "switch.door_open_4|turn_on" {
			t.Errorf("вызвано %q, ожидалось switch.door_open_4|turn_on", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("действие Home Assistant не выполнено")
	}
}

// Валидация не даёт сохранить правило с действием, которое никогда не
// сработает (неизвестный домен, неподходящее действие, пустая сущность).
func TestValidateRuleHomeAssistantAction(t *testing.T) {
	if err := validateRuleActions(domain.SecurityActions{
		HomeAssistant: &domain.SecurityHomeAssistantAction{},
	}); err == nil {
		t.Error("пустая сущность должна отклоняться")
	}
	if err := validateRuleActions(domain.SecurityActions{
		HomeAssistant: &domain.SecurityHomeAssistantAction{
			EntityID: "switch.door_open_4", Action: "press",
		},
	}); err == nil {
		t.Error("действие press для реле должно отклоняться")
	}
	if err := validateRuleActions(domain.SecurityActions{
		HomeAssistant: &domain.SecurityHomeAssistantAction{
			EntityID: "switch.door_open_4", Action: "turn_on",
		},
	}); err != nil {
		t.Errorf("правильное действие отклонено: %v", err)
	}
}
