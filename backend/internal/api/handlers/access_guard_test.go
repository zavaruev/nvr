package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
)

// fakeAPIKeyResolver — подмена сервиса ключей без базы: проверка хэша,
// отзыва и блокировки живёт в настоящем сервисе, здесь важно только то,
// что guard опознаёт ключ доступа и отдаёт того же пользователя дальше,
// по тому же пути, что и JWT.
type fakeAPIKeyResolver struct {
	user  *domain.User
	calls int
}

func (f *fakeAPIKeyResolver) UserByToken(_ context.Context, token string) (*domain.User, bool) {
	f.calls++
	if token == "nvr_good" && f.user != nil {
		return f.user, true
	}
	return nil, false
}

func guardWithAPIKeys(f *fakeAPIKeyResolver) *AccessGuard {
	return NewAccessGuard(nil, nil, nil, nil, f)
}

func TestAccessGuardResolvesAPIKeyFromBearer(t *testing.T) {
	owner := &domain.User{ID: uuid.New(), Username: "owner", Role: "admin"}
	g := guardWithAPIKeys(&fakeAPIKeyResolver{user: owner})

	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/x/snapshot", nil)
	r.Header.Set("Authorization", "Bearer nvr_good")
	if got := g.User(r); got == nil || got.ID != owner.ID {
		t.Fatalf("Bearer ключ не опознан: got %v, want owner %s", got, owner.ID)
	}
}

func TestAccessGuardResolvesAPIKeyFromQueryToken(t *testing.T) {
	owner := &domain.User{ID: uuid.New(), Username: "owner", Role: "admin"}
	g := guardWithAPIKeys(&fakeAPIKeyResolver{user: owner})

	// Тег <img> заголовок передать не умеет — тот же ключ приходит параметром.
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/x/snapshot?token=nvr_good", nil)
	if got := g.User(r); got == nil || got.ID != owner.ID {
		t.Fatalf("ключ из ?token= не опознан: got %v, want owner %s", got, owner.ID)
	}
}

func TestAccessGuardRejectsUnknownAPIKey(t *testing.T) {
	owner := &domain.User{ID: uuid.New(), Username: "owner", Role: "admin"}
	g := guardWithAPIKeys(&fakeAPIKeyResolver{user: owner})

	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/x/snapshot", nil)
	r.Header.Set("Authorization", "Bearer nvr_bad")
	if got := g.User(r); got != nil {
		t.Fatalf("неизвестный ключ опознан как %v, want nil", got)
	}
}

func TestAccessGuardDoesNotConsultAPIKeysForSessionToken(t *testing.T) {
	owner := &domain.User{ID: uuid.New(), Username: "owner", Role: "admin"}
	fake := &fakeAPIKeyResolver{user: owner}
	g := guardWithAPIKeys(fake)

	// Строка без префикса nvr_ — не ключ доступа: резолвер смотреть не должен,
	// дальше работает прежняя JWT-проверка (здесь tokenAuth нет — итог nil).
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/x/snapshot", nil)
	r.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ1c2VyX2lkIjoiYSJ9.sig")
	if got := g.User(r); got != nil {
		t.Fatalf("JWT без tokenAuth опознан как %v, want nil", got)
	}
	if fake.calls != 0 {
		t.Fatalf("резолвер ключей вызван для JWT-строки %d раз, want 0", fake.calls)
	}
}

func TestAccessGuardAPIKeyWithoutResolver(t *testing.T) {
	g := NewAccessGuard(nil, nil, nil, nil, nil)

	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/x/snapshot", nil)
	r.Header.Set("Authorization", "Bearer nvr_good")
	if got := g.User(r); got != nil {
		t.Fatalf("ключ без резолвера опознан как %v, want nil", got)
	}
}
