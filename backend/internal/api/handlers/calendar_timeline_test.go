package handlers

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nvr/backend/internal/domain"
)

func TestDetectionKindExprIncludesMotion(t *testing.T) {
	expr := detectionKindExpr("e.")
	if !strings.Contains(expr, "e.object_class = 'motion' THEN 'motion'") {
		t.Fatalf("detectionKindExpr() does not classify motion separately: %s", expr)
	}
	// crossing должен проверяться или motion не должен перезатираться объектами.
	motionIdx := strings.Index(expr, "'motion'")
	elseIdx := strings.Index(expr, "ELSE 'object'")
	if motionIdx < 0 || elseIdx < 0 || motionIdx > elseIdx {
		t.Fatalf("expected motion branch before ELSE object in %s", expr)
	}
}

func TestParseBucketSeconds(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want float64
	}{
		{
			name: "omitted defaults to 60",
			url:  "/api/v1/recordings/timeline?date=2026-12-16",
			want: 60,
		},
		{
			name: "invalid string falls back to 60",
			url:  "/api/v1/recordings/timeline?bucket_sec=abc",
			want: 60,
		},
		{
			name: "valid fine bucket 15",
			url:  "/api/v1/recordings/timeline?bucket_sec=15",
			want: 15,
		},
		{
			name: "clamps below 10",
			url:  "/api/v1/recordings/timeline?bucket_sec=1",
			want: 10,
		},
		{
			name: "clamps above 300",
			url:  "/api/v1/recordings/timeline?bucket_sec=9999",
			want: 300,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.url, nil)
			if got := parseBucketSeconds(req); got != tc.want {
				t.Fatalf("parseBucketSeconds(%q) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
}

func TestParseDetectionClassesAcceptsMotion(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/v1/recordings/timeline?detection_class=motion,object", nil)
	got := parseDetectionClasses(req)
	if len(got) != 2 || got[0] != "motion" || got[1] != "object" {
		t.Fatalf("parseDetectionClasses() = %#v, want [motion object]", got)
	}
}

func TestValidateCameraTimezone(t *testing.T) {
	valid := []string{"", "  ", "Asia/Yekaterinburg", "Europe/Moscow", "UTC"}
	for _, tz := range valid {
		if err := domain.ValidateCameraTimezone(tz); err != nil {
			t.Fatalf("ValidateCameraTimezone(%q) unexpected error: %v", tz, err)
		}
	}

	invalid := []string{"Local", "local", "Mars/Olympus", "UTC+5"}
	for _, tz := range invalid {
		if err := domain.ValidateCameraTimezone(tz); err == nil {
			t.Fatalf("ValidateCameraTimezone(%q) expected error, got nil", tz)
		}
	}
}

func TestCameraTimezoneFromSettings(t *testing.T) {
	if got := domain.CameraTimezoneFromSettings(nil); got != "" {
		t.Fatalf("nil settings = %q, want empty", got)
	}
	if got := domain.CameraTimezoneFromSettings(map[string]any{"timezone": " Asia/Yekaterinburg "}); got != "Asia/Yekaterinburg" {
		t.Fatalf("got %q, want Asia/Yekaterinburg", got)
	}
	if got := domain.CameraTimezoneFromSettings(map[string]any{"timezone": 123}); got != "" {
		t.Fatalf("non-string timezone = %q, want empty", got)
	}
}

func TestResolveTimelineZoneQueryOverride(t *testing.T) {
	h := &RecordingHandler{}
	req := httptest.NewRequest("GET", "/api/v1/recordings/timeline?date=2026-12-16&tz=Asia/Yekaterinburg", nil)
	loc, sqlName, jsonName := h.resolveTimelineZone(req, nil)
	if loc == nil || loc.String() != "Asia/Yekaterinburg" {
		t.Fatalf("loc = %v, want Asia/Yekaterinburg", loc)
	}
	if sqlName != "Asia/Yekaterinburg" || jsonName != "Asia/Yekaterinburg" {
		t.Fatalf("sql=%q json=%q, want Asia/Yekaterinburg", sqlName, jsonName)
	}
}
