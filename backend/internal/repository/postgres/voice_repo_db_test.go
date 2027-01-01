package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// Голосовой эталон с привязкой к карточке лица: фильтр списка по face_id
// находит только свои эталоны и отдаёт имя карточки из JOIN, а update
// с enabled=nil не трогает включение — иначе переименование эталона
// молча включило бы обратно запись, которую оператор выключил.
func TestVoicePrintFaceBindingAndEnabledUpdate(t *testing.T) {
	repo := NewRecognitionRepo(testPool(t))
	ctx := context.Background()

	face := &domain.KnownFace{Name: "Голос " + uuid.NewString(), Enabled: true}
	if err := repo.CreateFace(ctx, face, []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.DeleteFace(ctx, face.ID) })

	voice := &domain.VoicePrint{
		Name:      "эталон " + uuid.NewString(),
		FaceID:    &face.ID,
		Embedding: []float32{1, 0, 0},
		Model:     "test",
		Enabled:   true,
	}
	if err := repo.CreateVoicePrint(ctx, voice); err != nil {
		t.Fatal(err)
	}
	// Удаление карточки сносит и эталон (ON DELETE CASCADE) — убирать
	// голос отдельно в cleanup не нужно, но на случай падения теста
	// порядок не важен: DeleteFace идемпотентен дублям по отсутствию.
	t.Cleanup(func() { repo.DeleteVoicePrint(ctx, voice.ID) })

	got, err := repo.ListVoices(ctx, true, &face.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range got {
		if v.ID == voice.ID {
			found = true
			if v.FaceName != face.Name {
				t.Fatalf("имя карточки %q, ожидалось %q", v.FaceName, face.Name)
			}
			if v.FaceID == nil || *v.FaceID != face.ID {
				t.Fatalf("face_id не сохранён: %+v", v)
			}
		}
	}
	if !found {
		t.Fatalf("фильтр по face_id не нашёл эталон: %+v", got)
	}

	// Выключение применяется явным false.
	off := false
	if _, err := repo.UpdateVoicePrint(ctx, voice.ID, voice.Name, nil, &face.ID, &off); err != nil {
		t.Fatal(err)
	}
	// Переименование без enabled не должно включать эталон обратно.
	renamed := voice.Name + " (новое)"
	updated, err := repo.UpdateVoicePrint(ctx, voice.ID, renamed, nil, &face.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled {
		t.Fatal("update с enabled=nil включил выключенный эталон")
	}
	if updated.Name != renamed || updated.FaceName != face.Name {
		t.Fatalf("update потерял имя или карточку: %+v", updated)
	}
}
