package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Настройки голосового шлюза живут в строке настроек звука, поэтому они
// обязаны переживать запись и чтение и очищаться пустым объектом: без
// второго свойства снять override было бы невозможно, а он один раз
// заданный остался бы навсегда.
func TestVoiceGatewaySettingsRoundTrip(t *testing.T) {
	pool := audioTestPool(t)
	ctx := context.Background()
	repo := NewAudioRepo(pool)

	camID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO cameras (id, name, rtsp_url) VALUES ($1, $2, $3)`,
		camID, "voice-"+camID.String()[:8], "rtsp://127.0.0.1/test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM cameras WHERE id = $1`, camID) })

	on := true
	got, err := repo.UpdateSettings(ctx, camID, domain.UpdateAudioSettingsRequest{
		VoiceGatewayEnabled:  &on,
		VoiceGatewaySettings: map[string]any{"pause_endpoint": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.VoiceGatewayEnabled || got.VoiceGatewaySettings["pause_endpoint"] != true {
		t.Fatalf("voice settings were dropped on update: %+v", got)
	}

	// Пустой объект снимает override: COALESCE не должен считать его «не прислали».
	got, err = repo.UpdateSettings(ctx, camID, domain.UpdateAudioSettingsRequest{
		VoiceGatewaySettings: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.VoiceGatewaySettings) != 0 || !got.VoiceGatewayEnabled {
		t.Fatalf("empty object must clear overrides and keep the switch: %+v", got)
	}

	read, err := repo.GetSettings(ctx, camID)
	if err != nil || len(read.VoiceGatewaySettings) != 0 || !read.VoiceGatewayEnabled {
		t.Fatalf("read back differs: %+v %v", read, err)
	}
}

// Частичный PATCH (например, включение динамика перед разговором) не должен
// стирать настройки голосового шлюза. nil-карта в interface{} не равна nil:
// pgx кодирует её как jsonb 'null', а COALESCE пропускает только SQL NULL.
func TestAPartialAudioUpdateKeepsVoiceSettings(t *testing.T) {
	pool := audioTestPool(t)
	ctx := context.Background()
	repo := NewAudioRepo(pool)

	camID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO cameras (id, name, rtsp_url) VALUES ($1, $2, $3)`,
		camID, "voice-"+camID.String()[:8], "rtsp://127.0.0.1/test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM cameras WHERE id = $1`, camID) })

	on := true
	if _, err := repo.UpdateSettings(ctx, camID, domain.UpdateAudioSettingsRequest{
		VoiceGatewayEnabled:  &on,
		VoiceGatewaySettings: map[string]any{"pause_endpoint": true},
	}); err != nil {
		t.Fatal(err)
	}

	speaker := true
	got, err := repo.UpdateSettings(ctx, camID, domain.UpdateAudioSettingsRequest{
		SpeakerEnabled: &speaker,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.VoiceGatewayEnabled || got.VoiceGatewaySettings["pause_endpoint"] != true {
		t.Fatalf("a partial patch wiped the voice settings: %+v", got)
	}
}
