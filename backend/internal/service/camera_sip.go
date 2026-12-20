package service

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/rs/zerolog/log"
)

// CameraSIPStatus — состояние SIP на самой камере и в нашей телефонной сети.
type CameraSIPStatus struct {
	// Supported — камера OpenIPC: её SIP-настройки можно прочитать и задать
	// через API Majestic. У камер других производителей такого пути нет.
	Supported bool `json:"supported"`
	// Enabled — включён ли SIP на камере (sip.enabled в конфигурации Majestic).
	Enabled bool `json:"enabled"`
	// Server, Username, CallTarget — что прописано на камере сейчас.
	Server     string `json:"server,omitempty"`
	Port       int    `json:"port,omitempty"`
	Username   string `json:"username,omitempty"`
	CallTarget string `json:"call_target,omitempty"`
	// Наша линия, если она заведена для этой камеры.
	AccountID     string `json:"account_id,omitempty"`
	AccountNumber string `json:"account_number,omitempty"`
	// Registered — зарегистрирована ли линия на нашей станции (nil — не знаем).
	Registered *bool `json:"registered,omitempty"`
	// OnOurServer — прописан ли на камере наш сервер.
	OnOurServer bool `json:"on_our_server"`
	// OurAddress и OurPort — что мы считаем адресом нашего SIP-сервера.
	// Отдаём интерфейсу, чтобы оператор видел, к чему именно ведём камеру.
	OurAddress string `json:"our_address,omitempty"`
	OurPort    int    `json:"our_port,omitempty"`
	// Error — почему не удалось спросить камеру или почему нечего показать.
	Error string `json:"error,omitempty"`
}

// CameraSIPService — SIP на камерах OpenIPC: состояние и перевод на наш сервер.
//
// Зачем это отдельно от домофонии. Там линия заводится человеком, здесь —
// из карточки камеры: оператор видит, что SIP на камере не настроен, и одной
// кнопкой получает линию на нашей станции и реквизиты в камере. Раньше это
// делали руками: завести абонента в «Домофонии», затем через SSH править
// конфигурацию Majestic и перезапускать его.
type CameraSIPService struct {
	repo *postgres.CameraRepo
	sip  *postgres.SipRepo
	// builder пересобирает конфигурацию Asterisk из базы. Может быть nil:
	// тогда станция увидит нового абонента после своей же синхронизации.
	builder *SipConfigBuilder
	// status — источник регистраций у Asterisk. Может быть nil.
	status SipStatusSource
	// port — порт SIP нашего сервера (обычно 5060).
	port int
}

func NewCameraSIPService(repo *postgres.CameraRepo, sip *postgres.SipRepo,
	builder *SipConfigBuilder, status SipStatusSource, port int) *CameraSIPService {
	if port == 0 {
		port = 5060
	}
	return &CameraSIPService{repo: repo, sip: sip, builder: builder, status: status, port: port}
}

// clientFor готовит клиента Majestic и учётные данные камеры.
func (s *CameraSIPService) clientFor(ctx context.Context, id uuid.UUID) (*domain.Camera, *MajesticClient, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if cam.IP == "" {
		return nil, nil, fmt.Errorf("у камеры не задан IP-адрес")
	}
	username, password := credentialsFromSettings(cam.Settings)
	if username == "" {
		username = "root"
	}
	return cam, NewMajesticClient(cam.IP, username, password), nil
}

// ourAddress — адрес нашего SIP-сервера, каким его видят камеры в локальной сети.
func (s *CameraSIPService) ourAddress() string {
	return ServerIP()
}

// findAccount ищет линию камеры: сначала по привязке, затем по адресу
// устройства, затем по совпадению номера с тем, что прописан на камере.
//
// Три способа нужны, потому что привязка к камере появилась позже самих
// абонентов: у старых линий (камера «Кухня», «на гараже») в базе есть и
// адрес, и номер, а привязки к камере могло не быть.
func (s *CameraSIPService) findAccount(ctx context.Context, cam *domain.Camera, username string) *domain.SipAccount {
	if s.sip == nil {
		return nil
	}
	accounts, err := s.sip.ListAccounts(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("не удалось прочитать абонентов SIP")
		return nil
	}
	for i := range accounts {
		a := &accounts[i]
		if a.CameraID != nil && *a.CameraID == cam.ID {
			return a
		}
	}
	for i := range accounts {
		if cam.IP != "" && accounts[i].Host == cam.IP {
			return &accounts[i]
		}
	}
	if username != "" {
		for i := range accounts {
			a := &accounts[i]
			// Линию ищем по номеру только если она свободна или уже эта
			// камера: на камере мог остаться номер от прежней настройки
			// (например, 108 от «Кухни»), и привязывать чужую линию к
			// этой камере нельзя.
			if a.Number != username {
				continue
			}
			if a.CameraID != nil && *a.CameraID != cam.ID {
				continue
			}
			if a.Host != "" && a.Host != cam.IP {
				continue
			}
			return a
		}
	}
	return nil
}

// Status читает SIP-настройки камеры и сопоставляет их с нашей телефонной сетью.
func (s *CameraSIPService) Status(ctx context.Context, id uuid.UUID) (*CameraSIPStatus, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	st := &CameraSIPStatus{OurAddress: s.ourAddress(), OurPort: s.port}
	if !strings.EqualFold(string(cam.Vendor), "openipc") {
		st.Error = "SIP-настройки камеры видны только у OpenIPC"
		return st, nil
	}
	if cam.IP == "" {
		st.Error = "у камеры не задан IP-адрес"
		return st, nil
	}
	cam, client, err := s.clientFor(ctx, id)
	if err != nil {
		st.Error = err.Error()
		return st, nil
	}
	st.Supported = true

	cfg, err := client.GetConfig(ctx)
	if err != nil {
		st.Error = "камера не ответила: " + err.Error()
		return st, nil
	}
	if sip, ok := cfg["sip"].(map[string]any); ok {
		st.Enabled, _ = sip["enabled"].(bool)
		st.Server, _ = sip["server"].(string)
		st.Username, _ = sip["username"].(string)
		st.CallTarget, _ = sip["callTarget"].(string)
		if p, ok := sip["port"].(float64); ok {
			st.Port = int(p)
		}
	}
	st.OnOurServer = st.Server != "" && s.ourAddress() != "" && st.Server == s.ourAddress()

	if acc := s.findAccount(ctx, cam, st.Username); acc != nil {
		st.AccountID = acc.ID.String()
		st.AccountNumber = acc.Number
		if s.status != nil {
			if nums, err := s.status.RegisteredNumbers(ctx); err == nil {
				if reg, ok := nums[acc.Number]; ok {
					v := reg
					st.Registered = &v
				}
			}
		}
	}
	return st, nil
}

// Enable переводит камеру на наш SIP-сервер.
//
// Если линии у камеры ещё нет — заводит абонента в нашей телефонной сети
// (вид «камера», номер — из последнего октета IP камеры, если он свободен),
// затем прописывает реквизиты в сам Majestic и перезапускает его.
func (s *CameraSIPService) Enable(ctx context.Context, id uuid.UUID) (*CameraSIPStatus, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(string(cam.Vendor), "openipc") {
		return nil, fmt.Errorf("настройка SIP с сервера поддерживается только для камер OpenIPC")
	}
	if s.sip == nil {
		return nil, fmt.Errorf("домофония на этом сервере не настроена")
	}
	addr := s.ourAddress()
	if addr == "" {
		return nil, fmt.Errorf("не удалось определить адрес сервера в локальной сети")
	}

	// Что сейчас прописано на камере: из этого берём номер для поиска линии.
	cam, client, err := s.clientFor(ctx, id)
	if err != nil {
		return nil, err
	}
	cfg, err := client.GetConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("камера не ответила: %v", err)
	}
	currentUser := ""
	if sip, ok := cfg["sip"].(map[string]any); ok {
		currentUser, _ = sip["username"].(string)
	}

	acc := s.findAccount(ctx, cam, currentUser)
	if acc == nil {
		// Новой линии нужен свободный номер: по умолчанию — последний октет
		// адреса камеры (192.168.1.106 → 106), это привычная нумерация парка.
		number, err := s.freeCameraNumber(ctx, cam.IP)
		if err != nil {
			return nil, err
		}
		acc = &domain.SipAccount{
			Number:   number,
			Password: newLinePassword(),
			Kind:     domain.SipKindCamera,
			Name:     cam.Name,
			CameraID: &cam.ID,
			Host:     cam.IP,
			Vendor:   "openipc",
			Enabled:  true,
		}
		if err := s.sip.CreateAccount(ctx, acc); err != nil {
			return nil, fmt.Errorf("не удалось завести линию: %v", err)
		}
		log.Info().Str("камера", cam.Name).Str("номер", acc.Number).Msg("заведена SIP-линия камеры")
	}
	// Привязку к камере проставляем и у найденной по адресу линии: иначе
	// следующая проверка снова искала бы её по адресу, а карточка камеры
	// не знала бы, какая это линия.
	if acc.CameraID == nil || *acc.CameraID != cam.ID {
		acc.CameraID = &cam.ID
		if err := s.sip.UpdateAccount(ctx, acc); err != nil {
			log.Warn().Err(err).Msg("не удалось привязать SIP-линию к камере")
		}
	}
	if s.builder != nil {
		if err := s.builder.Sync(ctx); err != nil {
			log.Error().Err(err).Msg("не удалось пересобрать конфигурацию SIP")
		}
	}
	// Пароль линии в списке абонентов не отдаётся (см. ListAccounts) —
	// без него камера не зарегистрируется, поэтому берём его отдельно.
	if acc.Password == "" {
		if full, err := s.sip.GetAccount(ctx, acc.ID); err == nil {
			acc = full
		}
	}

	// Реквизиты — в камеру. Раздел передаём целиком: Majestic принимает
	// части конфигурации, но для sip проще передать все поля, что он знает.
	target := s.groupTarget(ctx)
	sipCfg := map[string]any{
		"enabled":         true,
		"server":          addr,
		"port":            s.port,
		"username":        acc.Number,
		"password":        acc.Password,
		"localUri":        fmt.Sprintf("sip:%s@%s", acc.Number, addr),
		"callTarget":      target,
		"localIp":         cam.IP,
		"localPort":       s.port,
		"doRegister":      true,
		"registerExpires": 300,
		"rtpPortHint":     5004,
		"ringMode":        "sequential",
		"ringSeconds":     10,
		"ringCycles":      3,
		"authInbound":     false,
	}
	if err := client.SetConfig(ctx, map[string]any{"sip": sipCfg}); err != nil {
		return nil, fmt.Errorf("камера не приняла настройки SIP: %v", err)
	}
	// SIP применяется только после перезапуска Majestic (проверено на
	// камере «на гараже»: до перезапуска регистрации не было).
	if err := client.Restart(ctx); err != nil {
		log.Warn().Err(err).Str("камера", cam.IP).Msg("не удалось перезапустить Majestic после настройки SIP")
	}
	log.Info().Str("камера", cam.Name).Str("номер", acc.Number).
		Str("сервер", addr).Msg("камера переведена на наш SIP-сервер")
	return s.Status(ctx, id)
}

// freeCameraNumber подбирает свободный номер для линии камеры.
//
// Сначала пробуем последний октет адреса (192.168.1.106 → 106): так нумерованы
// устройства в парке. Если он занят — следующий свободный в диапазоне
// устройств (100–199).
func (s *CameraSIPService) freeCameraNumber(ctx context.Context, ip string) (string, error) {
	accounts, err := s.sip.ListAccounts(ctx)
	if err != nil {
		return "", fmt.Errorf("не удалось прочитать абонентов SIP: %v", err)
	}
	used := map[string]bool{}
	for _, a := range accounts {
		used[a.Number] = true
	}
	preferred := 0
	if parsed := net.ParseIP(ip).To4(); parsed != nil {
		preferred = int(parsed[3])
	}
	try := func(n int) (string, bool) {
		if n < 100 || n > 199 {
			return "", false
		}
		num := fmt.Sprintf("%d", n)
		if !used[num] {
			return num, true
		}
		return "", false
	}
	if num, ok := try(preferred); ok {
		return num, nil
	}
	for n := 100; n <= 199; n++ {
		if num, ok := try(n); ok {
			return num, nil
		}
	}
	return "", fmt.Errorf("нет свободных номеров для устройств (100–199)")
}

// groupTarget — куда камера звонит при нажатии кнопки вызова: первая
// группа вызова из нашей телефонной сети (обычно 200).
//
// Не константа: на другой установке группа может называться иначе, а
// выдумывать номер, которого нет в плане набора Asterisk, значило бы
// получить камеру, которая «звонит в пустоту».
func (s *CameraSIPService) groupTarget(ctx context.Context) string {
	if s.sip == nil {
		return ""
	}
	groups, err := s.sip.ListGroups(ctx)
	if err != nil {
		return ""
	}
	for _, g := range groups {
		if strings.HasPrefix(g.Number, "2") {
			return g.Number
		}
	}
	return ""
}
