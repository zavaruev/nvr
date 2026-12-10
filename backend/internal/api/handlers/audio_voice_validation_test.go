package handlers

import "testing"

// Белый список обязателен: шлюз молча игнорирует незнакомые ключи, поэтому
// опечатка без отказа выглядела бы как «настроено, но не работает».
func TestVoiceGatewaySettingsAllowlist(t *testing.T) {
	valid := map[string]any{
		"wake_word": "домовой", "wake_vosk_model": "config/vosk-model-small-ru-0.22",
		"wake_threshold": 0.35, "wake_highpass_hz": 180, "pause_endpoint": true,
		"streaming_stt": false, "webrtc": false, "attention_pip": true, "followup": "all",
	}
	if err := validateVoiceGatewaySettings(valid); err != nil {
		t.Fatalf("valid settings refused: %v", err)
	}
	if err := validateVoiceGatewaySettings(nil); err != nil {
		t.Fatalf("nothing to validate must pass: %v", err)
	}
	for name, bad := range map[string]map[string]any{
		"unknown key":  {"teleport": true},
		"wrong type":   {"pause_endpoint": "yes"},
		"out of range": {"wake_threshold": 7},
		"bad choice":   {"followup": "sometimes"},
		"empty word":   {"wake_word": ""},
	} {
		if err := validateVoiceGatewaySettings(bad); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
}

// Выключенная камера — это «не в работе» по определению самого NVR, а имя
// камеры уходит в env-подобные ключи шлюза и в таблицу Area роутера.
func TestVoiceEnableRequiresAnEnabledCameraWithMic(t *testing.T) {
	if err := validateVoiceEnable("livingroom", true, true); err != nil {
		t.Fatalf("valid room refused: %v", err)
	}
	if err := validateVoiceEnable("livingroom", false, true); err == nil {
		t.Fatal("a disabled camera must be refused")
	}
	if err := validateVoiceEnable("livingroom", true, false); err == nil {
		t.Fatal("a camera without a microphone must be refused")
	}
	if err := validateVoiceEnable("Living Room!", true, true); err == nil {
		t.Fatal("a bad room name must be refused")
	}
	// Дефис разрешён: так называется camera-corridor1.
	if err := validateVoiceEnable("camera-corridor1", true, true); err != nil {
		t.Fatalf("a hyphenated room must pass: %v", err)
	}
}
