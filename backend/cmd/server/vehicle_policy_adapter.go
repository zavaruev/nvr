package main

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nvr/backend/internal/repository/postgres"
)

// vehicleAttributePolicyAdapter сообщает подписчику, принимать ли атрибуты
// машины из событий о номерах.
//
// Отдельный адаптер, а не прямая зависимость от репозитория: пакет nats не
// должен знать про таблицу настроек, ему достаточно ответа «да/нет и с каким
// порогом».
//
// Значение кэшируется на минуту. Событие с номером приходит на каждую машину,
// проехавшую мимо камеры, и читать настройки из базы на каждое — лишняя
// нагрузка. Минута — компромисс: выключатель в интерфейсе начинает
// действовать достаточно быстро, а запросов почти нет.
type vehicleAttributePolicyAdapter struct {
	repo *postgres.RecognitionRepo
	// detection — настройки детекции по камерам: в них галочка «считать
	// атрибуты машины» (карточка детекции).
	detection *postgres.DetectionSettingsRepo

	mu            sync.Mutex
	at            time.Time
	enabled       bool
	minConfidence float64
	// perCamera — кэш решений по камерам: событие с номером приходит часто,
	// а настройка меняется раз в месяц. Ключ — идентификатор камеры.
	perCamera map[uuid.UUID]cameraAttrDecision
}

// cameraAttrDecision — закэшированное решение по одной камере и время чтения.
type cameraAttrDecision struct {
	computes bool
	at       time.Time
}

// newVehicleAttributePolicyAdapter создаёт адаптер с состоянием «принимаем».
//
// Начальное значение именно такое: до первого чтения настроек сервер не
// знает ничего, и терять данные из-за собственного старта незачем.
func newVehicleAttributePolicyAdapter(repo *postgres.RecognitionRepo, detection *postgres.DetectionSettingsRepo) *vehicleAttributePolicyAdapter {
	return &vehicleAttributePolicyAdapter{
		repo:      repo,
		detection: detection,
		enabled:   true,
		perCamera: map[uuid.UUID]cameraAttrDecision{},
	}
}

// VehicleAttributes возвращает (принимать, минимальная уверенность).
func (a *vehicleAttributePolicyAdapter) VehicleAttributes(ctx context.Context) (bool, float64) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.at.IsZero() && time.Since(a.at) < time.Minute {
		return a.enabled, a.minConfidence
	}

	if a.repo == nil {
		return a.enabled, a.minConfidence
	}

	settings, err := a.repo.GetRecognitionSettings(ctx)
	if err != nil {
		// Сбой чтения не выключает приём: потерять атрибуты из-за того, что
		// база моргнула, хуже, чем показать их. Кэш не обновляем — следующее
		// событие попробует прочитать настройки снова.
		log.Warn().Err(err).Msg("не удалось прочитать настройки атрибутов машины")
		return a.enabled, a.minConfidence
	}

	a.enabled = settings.Plates.VehicleAttributes
	a.minConfidence = settings.Plates.VehicleMinConfidence
	a.at = time.Now()
	return a.enabled, a.minConfidence
}

// CameraComputesVehicleAttributes сообщает, считать ли атрибуты машины для
// событий о номерах конкретной камеры.
//
// Галочка живёт в карточке детекции (detection_settings.vehicle_attributes).
// Выключенная галочка означает «модель на этой камере не работает»: детектор
// не считает атрибуты на серверном пути, а сервер не ходит за ними по
// снимку на пути камерном.
//
// Ошибка чтения трактуется как «считать»: пропустить атрибуты из-за
// недоступной базы хуже, чем посчитать лишний раз. Кэш при ошибке не
// обновляем — следующее событие прочитает настройку снова.
func (a *vehicleAttributePolicyAdapter) CameraComputesVehicleAttributes(ctx context.Context, cameraID uuid.UUID) bool {
	if a.detection == nil {
		return true
	}

	a.mu.Lock()
	// Десять секунд, а не минута: это галочка в карточке камеры, и оператор
	// ждёт, что она подействует сразу. Событие о номере приходит несколько
	// раз в минуту на камеру, поэтому лишних запросов к базе почти нет.
	if d, ok := a.perCamera[cameraID]; ok && time.Since(d.at) < 10*time.Second {
		a.mu.Unlock()
		return d.computes
	}
	a.mu.Unlock()

	// Чтение идёт без блокировки: запрос к базе не должен держать мьютекс,
	// через который проходят события остальных камер.
	settings, err := a.detection.GetIfExists(ctx, cameraID)
	if err != nil {
		log.Warn().Err(err).Str("camera_id", cameraID.String()).
			Msg("не удалось прочитать настройку атрибутов машины по камере")
		return true
	}
	computes := settings != nil && settings.VehicleAttributes

	a.mu.Lock()
	// Кэш чистим по ходу: без этого карта росла бы на каждую камеру и
	// никогда не уменьшалась, хотя камер в парке десятки, а не миллионы.
	if len(a.perCamera) > 128 {
		a.perCamera = map[uuid.UUID]cameraAttrDecision{}
	}
	a.perCamera[cameraID] = cameraAttrDecision{computes: computes, at: time.Now()}
	a.mu.Unlock()
	return computes
}
