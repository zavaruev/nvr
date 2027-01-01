package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/dvr"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/rs/zerolog/log"
)

// DVRService — видеорегистраторы (устройства): карточки, фоновый опрос и
// подключение их каналов к серверу как обычных камер.
//
// Не путать с RecorderService — тот пишет видео с камер сегментами и собирает
// клипы. Здесь речь про чужие устройства в сети: DVR/NVR/HVR со своими
// каналами, диском и архивом.
//
// Зачем сервер сам спрашивает регистратор. Каналы на регистраторе меняет не
// наш интерфейс, а человек у устройства: воткнул камеру, включил запись,
// поставил диск. Узнать об этом можно только опросом, поэтому раз в
// полминуты сервер сам заходит на устройство по его протоколу.
type DVRService struct {
	repo    *postgres.RecorderRepo
	cameras *CameraService
	// interval — как часто опрашивать регистраторы.
	interval time.Duration
	// timeout — сколько ждать ответа устройства на один запрос.
	timeout time.Duration
}

func NewDVRService(repo *postgres.RecorderRepo, cameras *CameraService) *DVRService {
	return &DVRService{
		repo:     repo,
		cameras:  cameras,
		interval: 30 * time.Second,
		timeout:  15 * time.Second,
	}
}

// List отдаёт все регистраторы с каналами и дисками.
func (s *DVRService) List(ctx context.Context) ([]domain.Recorder, error) {
	return s.repo.List(ctx)
}

// Get отдаёт один регистратор.
func (s *DVRService) Get(ctx context.Context, id uuid.UUID) (*domain.Recorder, error) {
	return s.repo.Get(ctx, id)
}

// Create заводит регистратор и сразу опрашивает его.
//
// Опрос тут же, а не через полминуты: оператор ждёт карточку с каналами и
// диском, и пустая карточка выглядела бы как ошибка ввода.
func (s *DVRService) Create(ctx context.Context, req domain.CreateRecorderRequest) (*domain.Recorder, error) {
	vendor := strings.TrimSpace(req.Vendor)
	if vendor == "" {
		vendor = dvr.VendorXiongmai
	}
	port := req.Port
	if port == 0 {
		port = dvr.DefaultPorts[strings.ToLower(vendor)]
	}

	rec := &domain.Recorder{
		ID:       uuid.New(),
		Name:     strings.TrimSpace(req.Name),
		Vendor:   vendor,
		Host:     strings.TrimSpace(req.Host),
		Port:     port,
		Username: strings.TrimSpace(req.Username),
		Password: req.Password,
		Disks:    []domain.RecorderDisk{},
		Channels: []domain.RecorderChannel{},
	}
	if err := s.repo.Create(ctx, rec); err != nil {
		return nil, err
	}

	// Ошибку опроса не отдаём наружу: регистратор мог быть просто выключен в
	// момент заведения, и карточка с текстом «не отвечает» полезнее, чем
	// отказ создать устройство.
	s.pollOne(ctx, rec)
	return s.repo.Get(ctx, rec.ID)
}

// Update меняет карточку регистратора.
func (s *DVRService) Update(ctx context.Context, id uuid.UUID, req domain.UpdateRecorderRequest) (*domain.Recorder, error) {
	rec, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// Переподключение к другому адресу: сведения об устройстве (модель,
	// серийник, диски, каналы) больше не про него — пусть их заполнит
	// ближайший опрос.
	reconnect := false
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		rec.Name = strings.TrimSpace(*req.Name)
	}
	if req.Vendor != nil && strings.TrimSpace(*req.Vendor) != "" {
		if strings.TrimSpace(*req.Vendor) != rec.Vendor {
			reconnect = true
		}
		rec.Vendor = strings.TrimSpace(*req.Vendor)
	}
	if req.Host != nil && strings.TrimSpace(*req.Host) != "" {
		if strings.TrimSpace(*req.Host) != rec.Host {
			reconnect = true
		}
		rec.Host = strings.TrimSpace(*req.Host)
	}
	if req.Port != nil {
		if *req.Port != rec.Port {
			reconnect = true
		}
		rec.Port = *req.Port
	}
	if req.Username != nil {
		if *req.Username != rec.Username {
			reconnect = true
		}
		rec.Username = strings.TrimSpace(*req.Username)
	}
	if req.Password != nil {
		rec.Password = *req.Password
		reconnect = true
	}
	if rec.Port == 0 {
		rec.Port = dvr.DefaultPorts[strings.ToLower(rec.Vendor)]
	}
	if err := s.repo.Update(ctx, rec); err != nil {
		return nil, err
	}
	if reconnect {
		rec.Online = false
		rec.LastError = ""
		s.pollOne(ctx, rec)
	}
	return s.repo.Get(ctx, id)
}

// Delete убирает регистратор из списка. Заведённые по нему камеры остаются:
// они уже самостоятельные камеры сервера, и решать их судьбу — оператору.
func (s *DVRService) Delete(ctx context.Context, id uuid.UUID) error {
	return s.repo.Delete(ctx, id)
}

// Refresh опрашивает один регистратор по требованию (кнопка «Обновить»).
func (s *DVRService) Refresh(ctx context.Context, id uuid.UUID) (*domain.Recorder, error) {
	rec, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	s.pollOne(ctx, rec)
	return s.repo.Get(ctx, id)
}

// RunPolling опрашивает все регистраторы по кругу, пока не попросят выйти.
func (s *DVRService) RunPolling(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	s.PollAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.PollAll(ctx)
		}
	}
}

// PollAll опрашивает все регистраторы.
//
// Ошибка одного устройства не мешает остальным: регистратор может быть
// выключен, и это его состояние, а не повод не опрашивать соседей.
func (s *DVRService) PollAll(ctx context.Context) {
	recorders, err := s.repo.List(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("регистраторы: не удалось получить список для опроса")
		return
	}
	for i := range recorders {
		s.pollOne(ctx, &recorders[i])
	}
}

// pollOne опрашивает один регистратор и сохраняет его состояние.
func (s *DVRService) pollOne(ctx context.Context, rec *domain.Recorder) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout*4)
	defer cancel()

	client, err := s.open(rec)
	if err != nil {
		s.markOffline(ctx, rec, err)
		return
	}
	defer client.Close()

	info, err := client.Info(ctx)
	if err != nil {
		s.markOffline(ctx, rec, err)
		return
	}

	channels, err := client.Channels(ctx)
	if err != nil {
		s.markOffline(ctx, rec, err)
		return
	}
	// Диски читаем после каналов: их отсутствие — не сбой опроса, а честное
	// «диска нет», поэтому ошибку здесь только пишем в журнал.
	disks, diskErr := client.Disks(ctx)
	if diskErr != nil {
		log.Debug().Err(diskErr).Str("регистратор", rec.Name).
			Msg("регистраторы: не удалось прочитать диски")
	}

	now := time.Now()
	rec.Online = true
	rec.LastError = ""
	rec.LastSeenAt = &now
	rec.Model = info.Model
	rec.Firmware = info.Firmware
	rec.Serial = info.Serial
	if info.Channels > 0 {
		rec.ChannelsTotal = info.Channels
	} else if len(channels) > 0 {
		// Часть устройств (Hikvision) число каналов в общих сведениях не
		// пишет — считаем по списку каналов.
		rec.ChannelsTotal = len(channels)
	}
	if !info.Time.IsZero() {
		deviceTime := info.Time
		rec.DeviceTime = &deviceTime
	}
	rec.Disks = make([]domain.RecorderDisk, 0, len(disks))
	for _, d := range disks {
		rec.Disks = append(rec.Disks, domain.RecorderDisk{
			Number: d.Number, SizeMB: d.SizeMB, FreeMB: d.FreeMB, Ready: d.Ready,
		})
	}

	// У XM в состоянии приходит больше слотов, чем каналов у устройства (у
	// HVR на 8 каналов — 32 слота). Лишние пустые слоты только засоряют
	// карточку, поэтому режем по числу каналов самого устройства.
	if rec.ChannelsTotal > 0 && len(channels) > rec.ChannelsTotal {
		channels = channels[:rec.ChannelsTotal]
	}
	rows := make([]domain.RecorderChannel, 0, len(channels))
	for _, ch := range channels {
		rows = append(rows, domain.RecorderChannel{
			RecorderID: rec.ID,
			Number:     ch.Number,
			// Имя канала есть не у всех производителей: XM его не отдаёт
			// вовсе, Hikvision даёт «IPCamera 01».
			Name:      ch.Name,
			Online:    ch.Online,
			Recording: ch.Recording,
			Bitrate:   ch.Bitrate,
		})
	}

	if err := s.repo.SavePoll(ctx, rec, rows); err != nil {
		log.Warn().Err(err).Str("регистратор", rec.Name).
			Msg("регистраторы: не удалось сохранить результат опроса")
	}
}

// open подключается к регистратору по его протоколу.
func (s *DVRService) open(rec *domain.Recorder) (dvr.Client, error) {
	return dvr.Open(dvr.Config{
		Vendor:   rec.Vendor,
		Host:     rec.Host,
		Port:     rec.Port,
		Username: rec.Username,
		Password: rec.Password,
		Timeout:  s.timeout,
	})
}

// markOffline записывает, что регистратор не ответил.
func (s *DVRService) markOffline(ctx context.Context, rec *domain.Recorder, err error) {
	// Сообщение устройства короткое, а подробности сетевой ошибки длинные —
	// в карточке они не нужны.
	reason := err.Error()
	if len(reason) > 300 {
		reason = reason[:300]
	}
	if saveErr := s.repo.MarkOffline(ctx, rec.ID, reason); saveErr != nil {
		log.Warn().Err(saveErr).Str("регистратор", rec.Name).
			Msg("регистраторы: не удалось записать состояние")
	}
}

// AttachChannel заводит камеру сервера по каналу регистратора.
//
// Поток берётся по RTSP самого регистратора: для XM это
// /cam/realmonitor?channel=N&subtype=S. Дальше камера живёт обычной жизнью —
// архив, детекции, всё остальное, — и регистратор ей больше не нужен.
func (s *DVRService) AttachChannel(ctx context.Context, recorderID uuid.UUID, channel int) (*domain.Camera, error) {
	rec, err := s.repo.Get(ctx, recorderID)
	if err != nil {
		return nil, err
	}
	var target *domain.RecorderChannel
	for i := range rec.Channels {
		if rec.Channels[i].Number == channel {
			target = &rec.Channels[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("канал %d не найден у регистратора", channel)
	}
	if target.CameraID != nil {
		return nil, fmt.Errorf("канал %d уже подключён к камере «%s»", channel, target.CameraName)
	}

	// Номер канала у нас с нуля, а в адресах RTSP — с единицы; у разных
	// производителей адрес потока свой:
	//   XM        — /cam/realmonitor?channel=N&subtype=0|1
	//   Hikvision — /Streaming/Channels/<N>01 | <N>02 (канал 2 → 201/202)
	rtspChannel := channel + 1
	mainStream, subStream := dvr.RTSPFor(rec.Vendor, rec.Host, rtspChannel)
	name := fmt.Sprintf("%s — канал %d", rec.Name, rtspChannel)
	cam, err := s.cameras.Create(ctx, domain.CreateCameraRequest{
		Name:       name,
		MainStream: mainStream,
		SubStream:  subStream,
		IP:         rec.Host,
		Vendor:     domain.Vendor(rec.Vendor),
		Username:   rec.Username,
		Password:   rec.Password,
	})
	if err != nil {
		return nil, fmt.Errorf("завести камеру: %w", err)
	}
	if err := s.repo.SetChannelCamera(ctx, recorderID, channel, &cam.ID); err != nil {
		return nil, err
	}
	return cam, nil
}

// DetachChannel отвязывает канал от камеры. Саму камеру не удаляем: оператор
// мог её уже настроить (детекции, зона, имя), и решать это ему.
func (s *DVRService) DetachChannel(ctx context.Context, recorderID uuid.UUID, channel int) error {
	return s.repo.SetChannelCamera(ctx, recorderID, channel, nil)
}

// RecorderByCamera сообщает, с какого регистратора заведена камера.
//
// Второй результат — false: камера не с регистратора, и архива у
// регистратора для неё нет.
func (s *DVRService) RecorderByCamera(ctx context.Context, cameraID uuid.UUID) (*domain.Recorder, *domain.RecorderChannel, bool) {
	rec, ch, err := s.repo.RecorderByCamera(ctx, cameraID)
	if err != nil {
		if errors.Is(err, postgres.ErrRecorderNotFound) {
			return nil, nil, false
		}
		log.Warn().Err(err).Msg("регистраторы: не удалось найти регистратор камеры")
		return nil, nil, false
	}
	return rec, ch, true
}

// Files читает записи канала из архива регистратора за указанное окно.
//
// Живой запрос к устройству, без кэша: список записей зависит от того, что
// сейчас на диске, а диск перезаписывается.
func (s *DVRService) Files(ctx context.Context, rec *domain.Recorder, channel int, from, to time.Time) ([]dvr.File, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout*4)
	defer cancel()

	client, err := s.open(rec)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return client.Files(ctx, channel, from, to)
}
