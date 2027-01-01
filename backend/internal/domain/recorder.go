package domain

import (
	"time"

	"github.com/google/uuid"
)

// Recorder — сетевой видеорегистратор (DVR/NVR/HVR), подключённый к серверу.
//
// Отдельная сущность, а не «камера с особенностями»: у регистратора свои
// каналы, свой диск и свой архив, а камеры в NVR — это лишь то, что с него
// взято по RTSP.
type Recorder struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	Vendor   string    `json:"vendor"`
	Host     string    `json:"host"`
	Port     int       `json:"port"`
	Username string    `json:"username"`
	// Password наружу не отдаётся: в интерфейсе есть только признак
	// «пароль задан».
	Password    string `json:"-"`
	HasPassword bool   `json:"has_password"`
	// Model, Firmware, Serial — то, что рассказало само устройство.
	Model         string     `json:"model"`
	Firmware      string     `json:"firmware"`
	Serial        string     `json:"serial"`
	ChannelsTotal int        `json:"channels_total"`
	Online        bool       `json:"online"`
	LastSeenAt    *time.Time `json:"last_seen_at,omitempty"`
	// LastError — почему устройство не ответило при последнем опросе.
	LastError string `json:"last_error"`
	// DeviceTime — часы регистратора: по ним идёт его архив.
	DeviceTime *time.Time `json:"device_time,omitempty"`
	// Disks — разделы дисков. Пустой список — диска нет.
	Disks    []RecorderDisk    `json:"disks"`
	Channels []RecorderChannel `json:"channels"`
	// Attached приходит только в списке: сколько каналов уже подключено к
	// серверу камерами (для подписи «3 из 4»).
	Attached  int       `json:"attached"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RecorderDisk — раздел диска регистратора.
type RecorderDisk struct {
	Number int   `json:"number"`
	SizeMB int64 `json:"size_mb"`
	FreeMB int64 `json:"free_mb"`
	Ready  bool  `json:"ready"`
}

// RecorderChannel — канал регистратора и его связь с камерой NVR.
type RecorderChannel struct {
	RecorderID uuid.UUID `json:"recorder_id"`
	Number     int       `json:"number"`
	Name       string    `json:"name"`
	Online     bool      `json:"online"`
	Recording  bool      `json:"recording"`
	// Bitrate — кбит/с; 0 — потока нет.
	Bitrate int `json:"bitrate"`
	// CameraID — камера, заведённая по этому каналу. Пусто — не подключён.
	CameraID *uuid.UUID `json:"camera_id,omitempty"`
	// CameraName — имя камеры для показа в карточке регистратора.
	CameraName string `json:"camera_name,omitempty"`
}

// CreateRecorderRequest — заведение регистратора.
type CreateRecorderRequest struct {
	Name     string `json:"name" validate:"required,min=1,max=255"`
	Vendor   string `json:"vendor"`
	Host     string `json:"host" validate:"required,min=1,max=255"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// UpdateRecorderRequest — частичное изменение карточки регистратора.
type UpdateRecorderRequest struct {
	Name     *string `json:"name,omitempty"`
	Vendor   *string `json:"vendor,omitempty"`
	Host     *string `json:"host,omitempty"`
	Port     *int    `json:"port,omitempty"`
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}
