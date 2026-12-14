package nats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// vehicleAttrsSubject — запрос атрибутов машины к детектору.
//
// Отдельная тема, а не кадр в общем конвейере: снимок события нужен один
// раз и разбор кадра ради него не нужен — номер уже прочитан камерой.
const vehicleAttrsSubject = "ai.vehicle.attrs"

// NATSVehicleAnalyzer считает атрибуты машины запросом к детектору.
//
// Реализует VehicleAttributeAnalyzer. Запрос-ответ, а не публикация:
// атрибуты нужны в том же событии, которое сейчас сохраняется, и порядок
// «сначала атрибуты, потом запись» даёт одну строку вместо двух.
type NATSVehicleAnalyzer struct {
	nc *nats.Conn
}

// NewNATSVehicleAnalyzer создаёт анализатор поверх готового соединения.
func NewNATSVehicleAnalyzer(nc *nats.Conn) *NATSVehicleAnalyzer {
	return &NATSVehicleAnalyzer{nc: nc}
}

// vehicleAttrsResponse — ответ детектора.
type vehicleAttrsResponse struct {
	Found bool `json:"found"`
	// Attributes — метаданные события с ключами vehicle_*. Пусто, если
	// модель не нашла машину или движок атрибутов выключен.
	Attributes map[string]any `json:"attributes"`
	Error      string         `json:"error"`
}

// VehicleAttributes отправляет снимок в детектор и возвращает атрибуты.
//
// cameraID нужен детектору, чтобы добрать соседние кадры этой же камеры,
// когда марку по снимку события прочитать не удалось: машина на соседнем
// кадре бывает ближе и ровнее. Без идентификатора детектор обойдётся
// одним снимком — это прежнее поведение.
//
// Пустая карта без ошибки означает «считать нечего»: машины в кадре нет,
// движок mm2 выключен или кадр слишком мелкий. Это не сбой, и событие
// сохраняется как обычно.
func (a *NATSVehicleAnalyzer) VehicleAttributes(ctx context.Context, cameraID uuid.UUID, jpeg []byte) (map[string]any, error) {
	if a == nil || a.nc == nil {
		return nil, fmt.Errorf("шина недоступна")
	}

	payload, err := json.Marshal(map[string]string{
		"camera_id": cameraID.String(),
		"image":     base64.StdEncoding.EncodeToString(jpeg),
	})
	if err != nil {
		return nil, fmt.Errorf("не удалось собрать запрос: %w", err)
	}

	msg, err := a.nc.RequestWithContext(ctx, vehicleAttrsSubject, payload)
	if err != nil {
		return nil, fmt.Errorf("детектор не ответил: %w", err)
	}

	var out vehicleAttrsResponse
	if err := json.Unmarshal(msg.Data, &out); err != nil {
		return nil, fmt.Errorf("непонятный ответ детектора: %w", err)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("детектор отказал: %s", out.Error)
	}
	if !out.Found {
		return nil, nil
	}
	return out.Attributes, nil
}
