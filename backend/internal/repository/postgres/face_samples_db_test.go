package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/domain"
)

// Тесты требуют отдельной БД с применёнными миграциями, чтобы не писать
// в рабочую базу NVR. Без TEST_DSN тесты пропускаются.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DSN")
	if dsn == "" {
		t.Skip("TEST_DSN is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestAddFaceSampleWithEmptyOptionalFields(t *testing.T) {
	repo := NewRecognitionRepo(testPool(t))
	ctx := context.Background()
	face := &domain.KnownFace{Name: "Тест " + uuid.NewString(), Enabled: true}
	if err := repo.CreateFace(ctx, face, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	s := &domain.FaceSample{Embedding: []float32{1, 0, 0}, PhotoPath: "local:/tmp/a.jpg", Source: "arrival"}
	// ThumbPath намеренно пустой: crop может не получиться, и это не должно
	// валить вставку — колонка NOT NULL DEFAULT ''.
	if err := repo.AddFaceSample(ctx, face.ID, s); err != nil {
		t.Fatalf("empty thumb must be stored as an empty string: %v", err)
	}
	got, err := repo.ListFaceSamples(ctx, face.ID, false)
	if err != nil || len(got) != 1 {
		t.Fatalf("expected one sample: %v %+v", err, got)
	}
}

func TestCreateFaceCarriesCardFields(t *testing.T) {
	repo := NewRecognitionRepo(testPool(t))
	ctx := context.Background()
	face := &domain.KnownFace{
		Name: "Карточка " + uuid.NewString(), Enabled: true,
		Honorific: "сэр", TelegramChatIDs: "543867556", TTSVoice: "aidar",
	}
	if err := repo.CreateFace(ctx, face, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetFace(ctx, face.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Honorific != "сэр" || got.TelegramChatIDs != "543867556" || got.TTSVoice != "aidar" {
		t.Fatalf("card fields were dropped on create: %+v", got)
	}
}
