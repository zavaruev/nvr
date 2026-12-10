package service

import "testing"

// Строка ровно в том виде, в каком её отдаёт /metrics живой камеры.
func TestParsePromLineReadsTheCPUModeLabel(t *testing.T) {
	name, labels, value, ok := parsePromLine(
		`node_cpu_seconds_total{cpu="0",mode="idle"} 17069.6`)
	if !ok || name != "node_cpu_seconds_total" || labels["mode"] != "idle" || value != 17069.6 {
		t.Fatalf("got %q %v %v %v", name, labels, value, ok)
	}
}
