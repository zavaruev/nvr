// Package dvr — работа с сетевыми видеорегистраторами (DVR/NVR/HVR) по их
// собственным протоколам.
//
// Зачем отдельный пакет. Регистратор — не камера: у него свои каналы, свой
// диск и свой архив, и узнать о них через ONVIF или RTSP нельзя. Каждый
// производитель говорит на своём языке, поэтому общение спрятано за общим
// интерфейсом Client, а выбор реализации — за фабрикой Open.
//
// Сейчас поддержан один производитель: Xiongmai (XM, XVR, «Sofia») —
// протокол DVRIP на порту 34567. Остальные добавляются рядом: свой файл и
// своя ветка в Open, интерфейс при этом не меняется.
package dvr

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// Вендоры регистраторов. Значение хранится в базе и приходит из интерфейса,
// поэтому это строки, а не перечисление типов.
const (
	// VendorXiongmai — Xiongmai/XM (XVR, DVR, HVR), протокол DVRIP.
	VendorXiongmai = "xiongmai"
	// VendorHikvision — Hikvision (NVR/DVR), протокол ISAPI (HTTP).
	VendorHikvision = "hikvision"
)

// DefaultPorts — порт протокола по умолчанию для каждого вендора.
//
// Нужен, чтобы в карточке регистратора поле «порт» можно было не заполнять:
// у XM это всегда 34567, и оператор не обязан это помнить.
var DefaultPorts = map[string]int{
	VendorXiongmai: 34567,
	// У Hikvision регистратор отвечает по обычному HTTP — ISAPI.
	VendorHikvision: 80,
}

// Config — адрес и учётные данные регистратора.
type Config struct {
	Vendor   string
	Host     string
	Port     int
	Username string
	Password string
	// Timeout — сколько ждать ответа устройства на один запрос. Ноль —
	// разумное значение по умолчанию: регистраторы отвечают секундами.
	Timeout time.Duration
}

// Info — краткие сведения об устройстве.
type Info struct {
	// Vendor — производитель в наших обозначениях (VendorXiongmai и т.п.).
	Vendor string
	// Model — плата или модель устройства, как её называет сам регистратор.
	Model    string
	Firmware string
	Serial   string
	// Channels — всего видеоканалов по мнению устройства.
	Channels int
	// Time — часы регистратора. Могут сильно расходиться с настоящими, и по
	// этому расхождению видно, что архив показывается не в том времени.
	Time time.Time
}

// Channel — состояние одного видеоканала регистратора.
type Channel struct {
	// Number — номер канала у производителя (с нуля).
	Number int
	// Name — название канала, если устройство его отдаёт.
	Name string
	// Online — идёт ли поток: у XM это «ненулевой битрейт».
	Online bool
	// Recording — ведёт ли регистратор запись этого канала.
	Recording bool
	// Bitrate — текущий битрейт в кбит/с (0 — потока нет).
	Bitrate int
}

// Disk — раздел диска регистратора.
type Disk struct {
	// Number — физический номер диска у устройства.
	Number int
	// SizeMB и FreeMB — объём и остаток в мегабайтах.
	SizeMB int64
	FreeMB int64
	// Ready — раздел отформатирован и доступен для записи.
	Ready bool
}

// File — запись в архиве регистратора.
type File struct {
	Channel int
	Name    string
	Start   time.Time
	End     time.Time
	// Size — размер файла в байтах.
	Size int64
	// Disk и Part — где лежит файл: номер диска и раздела.
	Disk int
	Part int
	// URI — готовая ссылка на воспроизведение, если устройство её даёт.
	// У Hikvision это rtsp://.../Streaming/tracks/201?starttime=…&endtime=…,
	// у XM такого поля нет — файл берут по имени.
	URI string
}

// Client — доступ к одному регистратору.
//
// Все методы идут по сети, поэтому принимают контекст: опрос устройства не
// должен держать страницу интерфейса дольше, чем оператор готов ждать.
// Реализация не обязана быть потокобезопасной — соединение живёт в пределах
// одного опроса.
type Client interface {
	Info(ctx context.Context) (Info, error)
	Channels(ctx context.Context) ([]Channel, error)
	Disks(ctx context.Context) ([]Disk, error)
	Files(ctx context.Context, channel int, from, to time.Time) ([]File, error)
	Close() error
}

// Open подключается к регистратору и выполняет вход.
//
// Соединение открывается заново на каждый опрос: держать его постоянно
// незачем (опрос раз в полминуты), а «протухшее» соединение с регистратором
// — обычное дело: устройство молча закрывает сессию через несколько минут.
func Open(cfg Config) (Client, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, fmt.Errorf("dvr: не указан адрес регистратора")
	}
	if cfg.Port == 0 {
		cfg.Port = DefaultPorts[normalizeVendor(cfg.Vendor)]
	}
	if cfg.Port == 0 {
		return nil, fmt.Errorf("dvr: не указан порт регистратора")
	}

	switch normalizeVendor(cfg.Vendor) {
	case VendorXiongmai:
		return openXM(cfg)
	case VendorHikvision:
		return openHik(cfg)
	default:
		return nil, fmt.Errorf("dvr: производитель %q пока не поддержан", cfg.Vendor)
	}
}

// normalizeVendor приводит название вендора к нашему написанию.
//
// В базе и в интерфейсе встречается и «xiongmai», и «XM», и «XVR» — это одно
// и то же устройство, и отказывать из-за написания было бы обидно.
func normalizeVendor(vendor string) string {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "", "xiongmai", "xm", "xvr", "dvr", "hvr", "sofia":
		return VendorXiongmai
	case "hikvision", "hik", "nvr-hikvision":
		return VendorHikvision
	default:
		return strings.ToLower(strings.TrimSpace(vendor))
	}
}

// RTSPFor возвращает адреса потоков канала регистратора.
//
// channel — номер канала с единицы. У XM это параметр запроса, у Hikvision —
// часть пути: канал 2 даёт 201 (основной поток) и 202 (дополнительный).
func RTSPFor(vendor, host string, channel int) (main, sub string) {
	switch normalizeVendor(vendor) {
	case VendorHikvision:
		return fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d01", host, channel),
			fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d02", host, channel)
	default:
		return fmt.Sprintf("rtsp://%s:554/cam/realmonitor?channel=%d&subtype=0", host, channel),
			fmt.Sprintf("rtsp://%s:554/cam/realmonitor?channel=%d&subtype=1", host, channel)
	}
}

// WithCredentials подставляет логин и пароль регистратора в адрес потока.
//
// Адрес воспроизведения архива Hikvision приходит без учётных данных
// (rtsp://host/Streaming/tracks/201/?starttime=…), а устройство требует их
// и на воспроизведении. Пароль экранируется — в нём бывают символы, которые
// в адресе имеют своё значение.
func WithCredentials(uri, username, password string) (string, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("dvr: разобрать адрес потока: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("dvr: непонятный адрес потока %q", uri)
	}
	if username != "" || password != "" {
		parsed.User = url.UserPassword(username, password)
	}
	return parsed.String(), nil
}

// FixRTSPPort заменяет в адресе потока порт HTTP-службы на порт RTSP.
//
// Hikvision в адресе воспроизведения архива отдаёт порт веб-службы
// (rtsp://host:80/Streaming/tracks/201/…): ссылка тогда не открывается —
// на 80-м порту RTSP нет. Если порт в ссылке совпадает с портом HTTP-API
// устройства, ставим RTSP-порт (по умолчанию 554).
func FixRTSPPort(uri string, httpPort int) string {
	parsed, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port := parsed.Port()
	if port == "" || port == "554" {
		return uri
	}
	if httpPort > 0 && port == fmt.Sprint(httpPort) || port == "80" {
		parsed.Host = net.JoinHostPort(parsed.Hostname(), "554")
	}
	return parsed.String()
}

// ShiftPlaybackStart сдвигает начало воспроизведения в адресе записи.
//
// Hikvision кладёт в адрес и начало, и конец записи
// (starttime=20261231T092623Z&endtime=…): время в них локальное, с
// суффиксом Z. Заменяем начало на нужное — так оператор начинает просмотр
// с середины записи, не дожидаясь её начала.
func ShiftPlaybackStart(uri string, at time.Time) string {
	const key = "starttime="
	idx := strings.Index(uri, key)
	if idx < 0 {
		return uri
	}
	start := idx + len(key)
	end := strings.IndexByte(uri[start:], '&')
	if end < 0 {
		end = len(uri) - start
	}
	value := at.In(time.Local).Format("20060102T150405") + "Z"
	return uri[:start] + value + uri[start+end:]
}
