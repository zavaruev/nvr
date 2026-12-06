package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Первый PATCH для камеры без строки настроек должен применять запрос.
//
// Раньше INSERT писал только camera_id, а ON CONFLICT не срабатывал на
// свежей строке — и включённая детекция оставалась выключенной без ошибки.
// На живом стенде это выглядело так: ответ API {"enabled":false} сразу
// после запроса {"enabled":true}.
func TestFirstUpdateAppliesTheRequestOnAFreshCamera(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewDetectionSettingsRepo(pool)

	camID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO cameras (id, name, rtsp_url) VALUES ($1, $2, $3)`,
		camID, "test-"+camID.String()[:8], "rtsp://127.0.0.1/test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM cameras WHERE id = $1`, camID) })

	enabled := true
	got, err := repo.Update(ctx, camID, domain.UpdateDetectionSettingsRequest{
		Enabled:     &enabled,
		DetectTypes: []string{"object", "face"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled {
		t.Fatal("the first PATCH created a row with enabled=false")
	}
	if len(got.DetectTypes) != 2 || got.DetectTypes[1] != "face" {
		t.Fatalf("detect_types were dropped: %v", got.DetectTypes)
	}
}
