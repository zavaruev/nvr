package handlers

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
)

// IntegrationAuth проверяет токен сервисов, которые обращаются к API лиц.
//
// Токен намеренно отделён и от пользовательского JWT, и от api_keys.
// Ключ NVR наследует права пользователя — а шлюзу, демону захвата и identity
// не нужны ни камеры, ни СКУД. Пустой токен закрывает вход целиком:
// сервис без токена не должен получать «открытый» эндпоинт по умолчанию.
func IntegrationAuth(expected string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if expected == "" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "интеграционный токен не настроен",
				})
				return
			}
			got := r.Header.Get("X-Integration-Token")
			if got == "" {
				if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
					got = strings.TrimSpace(auth[7:])
				}
			}
			// Хэшируем обе стороны: ConstantTimeCompare выходит рано, если
			// длины разные, и по времени ответа можно перебрать длину токена.
			gotHash := sha256.Sum256([]byte(got))
			wantHash := sha256.Sum256([]byte(expected))
			if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "неверный интеграционный токен",
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// IntegrationTokenFromEnv читает токен из окружения и сохраняет поведение
// «пусто = закрыто» в одном месте, чтобы его нельзя было забыть в роутере.
func IntegrationTokenFromEnv() string {
	return strings.TrimSpace(os.Getenv("FACE_API_TOKEN"))
}

// VoiceTokenFromEnv читает токен голосовой интеграции.
//
// Он отдельный от FACE_API_TOKEN намеренно: шлюзу не нужны ни запись лиц,
// ни их удаление, и утечка одного токена не должна открывать другой сервис.
// Пустой токен закрывает вход целиком, как и у лиц.
func VoiceTokenFromEnv() string {
	return strings.TrimSpace(os.Getenv("VOICE_API_TOKEN"))
}

// VoiceRegistryEnabledFromEnv -- глобальный выключатель голосовой надстройки.
//
// Пусто или ложное значение = выключено: тогда NVR ведёт себя как апстрим --
// нет ни голосовых маршрутов, ни подписи речи говорящим, ни фасада identity.
// Так наша надстройка остаётся полностью отключаемой одной переменной, а
// мерж с апстримом -- предсказуемым: весь наш код живёт под этим условием.
func VoiceRegistryEnabledFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("VOICE_REGISTRY_ENABLED"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// IdentityCompatAuth -- доступ к фасаду identity на NVR.
//
// Два способа, как было у самого identity: Bearer/интеграционный токен для
// сервисов (голосовой шлюз) и Basic для панели людей. Пустой токен не
// открывает эндпоинт: без него пускаем только Basic, а если не настроено
// ничего -- честно отвечаем 503.
func IdentityCompatAuth(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if basicAdminOK(r) {
				next.ServeHTTP(w, r)
				return
			}
			if token == "" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "интеграционный токен не настроен",
				})
				return
			}
			got := r.Header.Get("X-Integration-Token")
			if got == "" {
				if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
					got = strings.TrimSpace(auth[7:])
				}
			}
			gotHash := sha256.Sum256([]byte(got))
			wantHash := sha256.Sum256([]byte(token))
			if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "неверный интеграционный токен",
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// basicAdminOK проверяет логин панели людей.
//
// Пароль обязателен: пустой отключает Basic целиком, как в identity --
// иначе пустые учётные данные пускали бы всех.
func basicAdminOK(r *http.Request) bool {
	password := os.Getenv("IDENTITY_ADMIN_PASSWORD")
	if password == "" {
		return false
	}
	user := strings.TrimSpace(os.Getenv("IDENTITY_ADMIN_USER"))
	if user == "" {
		user = "identityadmin"
	}
	gotUser, gotPassword, ok := r.BasicAuth()
	if !ok {
		return false
	}
	userHash := sha256.Sum256([]byte(gotUser))
	wantUserHash := sha256.Sum256([]byte(user))
	passHash := sha256.Sum256([]byte(gotPassword))
	wantPassHash := sha256.Sum256([]byte(password))
	return subtle.ConstantTimeCompare(userHash[:], wantUserHash[:]) == 1 &&
		subtle.ConstantTimeCompare(passHash[:], wantPassHash[:]) == 1
}

// IntegrationFacesRouter собирает группу маршрутов с общей проверкой токена.
// Вынесено отдельно, чтобы тест мог вызвать её с пустым токеном без сети.
func IntegrationFacesRouter(token string, h *FaceIntegrationHandler) func(chi.Router) {
	return func(r chi.Router) {
		r.Use(IntegrationAuth(token))
		// Совместимые с прежним API распознавания пути: их вызывают демон
		// захвата (health) и identity (enroll/delete), не меняя своего кода.
		r.Get("/health", h.Health)
		r.Post("/enroll", h.Enroll)
		r.Delete("/enroll/{name}", h.DeleteEnrollment)
		r.Post("/detect", h.Detect)
		r.Post("/recognize", h.Recognize)
		// Префикс уже /faces; повторное /faces давало бы путь
		// /integration/faces/faces/{id}/samples, которого нет в контракте.
		r.Get("/{id}/samples", h.ListSamples)
		r.Post("/{id}/samples", h.AddSamples)
		r.Delete("/{id}/samples/{sampleID}", h.DeleteSample)
		r.Get("/{id}/samples/{sampleID}/photo", h.SamplePhoto)
		r.Post("/{id}/samples/from-event/{eventID}", h.AddSampleFromEvent)
	}
}
