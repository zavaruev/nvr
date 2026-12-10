package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvr/backend/internal/repository/postgres"
)

func TestCreateFaceKeepsCardFieldsFromTheRequest(t *testing.T) {
	dsn := os.Getenv("TEST_DSN")
	if dsn == "" {
		t.Skip("TEST_DSN is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	repo := postgres.NewRecognitionRepo(pool)
	h := NewRecognitionHandler(repo)
	body, _ := json.Marshal(map[string]any{
		"name":      "Карточка " + uuid.NewString(),
		"honorific": "мэм", "telegram_chat_ids": "1620243752", "tts_voice": "baya",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/faces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.CreateFace(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetFace(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Honorific != "мэм" || got.TelegramChatIDs != "1620243752" || got.TTSVoice != "baya" {
		t.Fatalf("handler dropped card fields: %+v", got)
	}
}
