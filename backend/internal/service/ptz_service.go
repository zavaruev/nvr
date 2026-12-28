package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// PTZServiceClient — управление поворотными камерами (PTZ) по ONVIF.
//
// ONVIF выбран как основной протокол: он поддерживается большинством
// PTZ-камер (Vivotek, Hikvision, Dahua, Axis) и не требует знания
// вендорских CGI. Профиль и токен PTZ-конфигурации определяются
// автоматически и кешируются, чтобы не дёргать камеру на каждую команду.
type PTZServiceClient struct {
	client *http.Client

	mu      sync.Mutex
	devices map[string]*ptzDevice // ip -> найденные токены
	// continuous — камеры, которые не понимают RelativeMove (V380 отвечает
	// InvalidPosition) и которым шаг подаётся через ContinuousMove с
	// таймером остановки.
	continuous map[string]bool
	// ports — на каком порту у камеры ONVIF. У большинства 80, но часть
	// прошивок выносит службу отдельно: у V380 (macro-video, проверено на
	// 192.168.1.181) это 8899, и без порта ни GetProfiles, ни GetStatus
	// не отвечают. Запоминаем порт после первого удачного запроса.
	ports map[string]int
	// soap — выбранная версия SOAP на камеру. Часть устройств (например,
	// Vivotek SD9364) принимает только 1.1 и отвечает на 1.2 ошибкой
	// пространства имён. Версию запоминаем, чтобы не платить лишним
	// запросом на каждую команду.
	soap map[string]soapVersion
}

// soapVersion — версия SOAP, которую понимает камера.
type soapVersion int

const (
	soapUnknown soapVersion = iota
	soap12                  // «современная»: application/soap+xml, action в заголовке
	soap11                  // старая: text/xml + SOAPAction
)

// ptzDevice — закешированные токены ONVIF для конкретной камеры.
type ptzDevice struct {
	MediaProfileToken string // обычно Profile1
	PTZConfigToken    string
	checkedAt         time.Time
}

// PTZStatus — текущее положение камеры и её возможности.
type PTZStatus struct {
	Pan      float64 `json:"pan"`
	Tilt     float64 `json:"tilt"`
	Zoom     float64 `json:"zoom"`
	Supports bool    `json:"supports_ptz"`
}

// ptzHTTPTimeout — сколько ждать ответа ONVIF.
//
// Восемь секунд не хватало XM-камерам (V380 и 192.168.1.115): на
// RelativeMove такая камера отвечает «200 OK» через 9,7 секунды — она
// сначала отрабатывает поворот, потом присылает ответ. Формально запрос
// исполнен, а у нас был таймаут и ошибка 502.
const ptzHTTPTimeout = 15 * time.Second

func NewPTZServiceClient() *PTZServiceClient {
	return &PTZServiceClient{
		client:     &http.Client{Timeout: ptzHTTPTimeout},
		devices:    make(map[string]*ptzDevice),
		ports:      make(map[string]int),
		continuous: make(map[string]bool),
		soap:       make(map[string]soapVersion),
	}
}

// SOAP-обёртки. Держим обе версии: ONVIF допускает и 1.1, и 1.2, а
// конкретная камера — только одну. Vivotek SD9364 принимает лишь 1.1.
const (
	soapEnvelope12 = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body>%s</s:Body>
</s:Envelope>`
	soapEnvelope11 = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>%s</s:Body>
</s:Envelope>`
)

// call выполняет ONVIF-запрос и возвращает тело ответа.
// call выполняет ONVIF-запрос, подбирая версию SOAP.
//
// Сначала пробуем запомненную версию (или 1.2 по умолчанию). Если камера
// ответила ошибкой пространства имён — повторяем запрос по SOAP 1.1 и
// запоминаем это. Так один клиент работает и с Hikvision/Dahua (1.2), и с
// Vivotek SD9364 (только 1.1).
func (p *PTZServiceClient) call(ctx context.Context, ip, username, password, service, action, body string) ([]byte, error) {
	if ip == "" {
		return nil, fmt.Errorf("camera has no IP address")
	}

	v := p.soapVersion(ip)
	if v == soapUnknown {
		v = soap12
	}

	data, err := p.callVersion(ctx, ip, username, password, service, action, body, v)
	if err == nil {
		p.setSoapVersion(ip, v)
		return data, nil
	}
	// Камера не поняла версию — переключаемся на другую и пробуем ещё раз.
	if isNamespaceFault(data) {
		other := soap11
		if v == soap11 {
			other = soap12
		}
		data2, err2 := p.callVersion(ctx, ip, username, password, service, action, body, other)
		if err2 == nil {
			p.setSoapVersion(ip, other)
			return data2, nil
		}
		return data2, err2
	}
	return data, err
}

func (p *PTZServiceClient) callVersion(ctx context.Context, ip, username, password, service, action, body string, v soapVersion) ([]byte, error) {
	envelope := soapEnvelope12
	contentType := fmt.Sprintf(`application/soap+xml; charset=utf-8; action="%s"`, action)
	if v == soap11 {
		envelope = soapEnvelope11
		contentType = "text/xml; charset=utf-8"
	}

	var lastErr error
	for _, port := range p.candidatePorts(ip) {
		url := fmt.Sprintf("http://%s/onvif/%s", ip, service)
		if port != 0 && port != 80 {
			url = fmt.Sprintf("http://%s:%d/onvif/%s", ip, port, service)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url,
			bytes.NewReader([]byte(fmt.Sprintf(envelope, body))))
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(username, password)
		req.Header.Set("Content-Type", contentType)
		if v == soap11 {
			// В SOAP 1.1 действие передаётся отдельным заголовком.
			req.Header.Set("SOAPAction", fmt.Sprintf(`"%s"`, action))
		}

		resp, err := p.client.Do(req)
		if err != nil {
			// Порт закрыт или не отвечает — пробуем следующий.
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			// 404 значит, что на этом порту ONVIF нет: у XM (V380 и только
			// что добавленная 192.168.1.115) на 80-м порту живёт только
			// веб-сервер камеры, а служба ONVIF — на 8899. Без этой ветки
			// перебор портов останавливался на первом же 404, и поворот
			// не работал вовсе, хотя до рабочего порта дело не доходило.
			if resp.StatusCode == http.StatusNotFound {
				lastErr = fmt.Errorf("onvif: служба %s не найдена на порту %d", service, port)
				continue
			}
			// Порт верный, ответила сама служба — запоминаем его. Тело
			// нужно вызывающему: по нему видно, ошибка это версии SOAP
			// или настоящий отказ камеры.
			p.rememberPort(ip, port)
			return data, fmt.Errorf("onvif returned status %d", resp.StatusCode)
		}
		p.rememberPort(ip, port)
		// ONVIF сообщает об ошибке внутри тела с кодом 200.
		if bytes.Contains(data, []byte("Fault")) {
			return data, fmt.Errorf("onvif fault: %s", extractFaultReason(data))
		}
		return data, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("onvif: no reachable port for %s", ip)
	}
	return nil, lastErr
}

// candidatePorts — какие порты перебирать для ONVIF.
//
// Запомненный порт — единственный: камера уже показала, где у неё служба,
// и перебирать заново при каждом запросе незачем. Пока порт не известен,
// идём по типовым: 80 (без порта в адресе), 8899 (V380/macro-video),
// 8000 и 8080 (Hikvision/Dahua).
func (p *PTZServiceClient) candidatePorts(ip string) []int {
	p.mu.Lock()
	saved, ok := p.ports[ip]
	p.mu.Unlock()
	if ok {
		return []int{saved}
	}
	return []int{0, 8899, 8000, 8080}
}

// rememberPort запоминает рабочий порт ONVIF для камеры.
func (p *PTZServiceClient) rememberPort(ip string, port int) {
	p.mu.Lock()
	p.ports[ip] = port
	p.mu.Unlock()
}

// soapVersion возвращает запомненную версию SOAP для камеры.
func (p *PTZServiceClient) soapVersion(ip string) soapVersion {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.soap[ip]
}

func (p *PTZServiceClient) setSoapVersion(ip string, v soapVersion) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.soap[ip] = v
}

// isNamespaceFault — камера не приняла версию SOAP.
func isNamespaceFault(data []byte) bool {
	return bytes.Contains(data, []byte("ter:Namespace")) ||
		bytes.Contains(data, []byte("Namespace Error"))
}

// resolveTokens определяет токен медиапрофиля и PTZ-конфигурации.
// Результат кешируется на час: токены на камере практически не меняются.
func (p *PTZServiceClient) resolveTokens(ctx context.Context, ip, username, password string) (*ptzDevice, error) {
	p.mu.Lock()
	if d, ok := p.devices[ip]; ok && time.Since(d.checkedAt) < time.Hour {
		p.mu.Unlock()
		return d, nil
	}
	p.mu.Unlock()

	// 1. Медиапрофиль
	body, err := p.call(ctx, ip, username, password, "media_service",
		"http://www.onvif.org/ver10/media/wsdl/GetProfiles",
		`<GetProfiles xmlns="http://www.onvif.org/ver10/media/wsdl"/>`)
	if err != nil {
		return nil, fmt.Errorf("get profiles: %w", err)
	}
	// Первый токен из ответа, кроме токенов конфигураций (они содержат "Configuration").
	profileToken := firstTokenMatching(body, func(t string) bool {
		return !strings.Contains(t, "Configuration") && t != "0"
	})
	if profileToken == "" {
		profileToken = "Profile1" // распространённое значение по умолчанию
	}

	// 2. Токен PTZ-конфигурации
	ptzToken := ""
	if data, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/GetConfigurations",
		`<GetConfigurations xmlns="http://www.onvif.org/ver20/ptz/wsdl"/>`); err == nil {
		ptzToken = firstTokenMatching(data, func(t string) bool {
			return strings.Contains(t, "ptz") || strings.Contains(t, "PTZ")
		})
	}

	dev := &ptzDevice{
		MediaProfileToken: profileToken,
		PTZConfigToken:    ptzToken,
		checkedAt:         time.Now(),
	}

	p.mu.Lock()
	p.devices[ip] = dev
	p.mu.Unlock()

	log.Debug().Str("ip", ip).Str("profile", profileToken).Str("ptz_config", ptzToken).
		Msg("ptz tokens resolved")
	return dev, nil
}

// GetStatus возвращает текущее положение камеры.
func (p *PTZServiceClient) GetStatus(ctx context.Context, ip, username, password string) (*PTZStatus, error) {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return nil, err
	}

	body := fmt.Sprintf(
		`<GetStatus xmlns="http://www.onvif.org/ver20/ptz/wsdl"><ProfileToken>%s</ProfileToken></GetStatus>`,
		dev.MediaProfileToken)
	data, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/GetStatus", body)
	if err != nil {
		return nil, err
	}

	st := &PTZStatus{Supports: true}
	st.Pan = parseAttrFloat(data, "PanTilt", "x")
	st.Tilt = parseAttrFloat(data, "PanTilt", "y")
	st.Zoom = parseAttrFloat(data, "Zoom", "x")
	return st, nil
}

// Move запускает непрерывное движение и через duration останавливает его.
// Это самый переносимый способ: он не зависит от поддержки AbsoluteMove.
func (p *PTZServiceClient) Move(ctx context.Context, ip, username, password string, pan, tilt, zoom float64, duration time.Duration) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	velocity := fmt.Sprintf(`<PanTilt x="%.3f" y="%.3f" xmlns="http://www.onvif.org/ver10/schema"/>`, pan, tilt)
	if zoom != 0 {
		velocity += fmt.Sprintf(`<Zoom x="%.3f" xmlns="http://www.onvif.org/ver10/schema"/>`, zoom)
	}

	body := fmt.Sprintf(
		`<ContinuousMove xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		   <Velocity>%s</Velocity>
		 </ContinuousMove>`,
		dev.MediaProfileToken, velocity)

	if _, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/ContinuousMove", body); err != nil {
		return err
	}

	// Останавливаем движение по таймеру: ContinuousMove сам не завершается.
	time.AfterFunc(duration, func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.Stop(stopCtx, ip, username, password); err != nil {
			log.Debug().Err(err).Str("ip", ip).Msg("ptz auto-stop failed")
		}
	})
	return nil
}

// Stop останавливает движение по всем осям.
func (p *PTZServiceClient) Stop(ctx context.Context, ip, username, password string) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	body := fmt.Sprintf(
		`<Stop xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken><PanTilt>true</PanTilt><Zoom>true</Zoom>
		 </Stop>`,
		dev.MediaProfileToken)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/Stop", body)
	return err
}

// GotoPreset переходит к сохранённой позиции.
func (p *PTZServiceClient) GotoPreset(ctx context.Context, ip, username, password, presetToken string) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	body := fmt.Sprintf(
		`<GotoPreset xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken><PresetToken>%s</PresetToken>
		 </GotoPreset>`,
		dev.MediaProfileToken, presetToken)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/GotoPreset", body)
	return err
}

// RelativeMove смещает камеру на заданный угол в градусах.
//
// Это основной способ слежения: команда завершается сама, и при падении
// бэкенда камера остаётся там, куда доехала, а не продолжает движение,
// как при ContinuousMove. Допустимые диапазоны (проверены на Vivotek
// SD9364): pan ±180°, tilt ±90°.
func (p *PTZServiceClient) RelativeMove(ctx context.Context, ip, username, password string,
	panDeg, tiltDeg, speed float64,
) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	panDeg = clampPTZ(panDeg, -180, 180)
	tiltDeg = clampPTZ(tiltDeg, -90, 90)
	speed = clampPTZ(speed, 0.05, 1)
	if speed == 0 {
		speed = 0.5
	}

	// Камера уже показала, что относительный шаг не понимает.
	if p.usesContinuous(ip) {
		return p.moveContinuous(ctx, ip, username, password, panDeg, tiltDeg, speed)
	}

	body := fmt.Sprintf(
		`<RelativeMove xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		   <Translation>
		     <PanTilt x="%.3f" y="%.3f" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/SphericalTranslationSpaceDegrees"/>
		   </Translation>
		   <Speed>
		     <PanTilt x="%.3f" y="%.3f" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/GenericSpeedSpace"/>
		   </Speed>
		 </RelativeMove>`,
		dev.MediaProfileToken, panDeg, tiltDeg, speed, speed)

	data, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/RelativeMove", body)
	if err == nil {
		return nil
	}
	// Камера не принимает относительный шаг: V380 отвечает InvalidPosition
	// на любое пространство. Запоминаем это и дальше подаём шаг через
	// ContinuousMove — иначе пульт и слежение молчат, хотя камера ездит.
	if isInvalidPosition(data) || isInvalidPosition([]byte(err.Error())) {
		log.Info().Str("ip", ip).
			Msg("ptz: камера не понимает RelativeMove — перехожу на ContinuousMove")
		p.setContinuous(ip, true)
		return p.moveContinuous(ctx, ip, username, password, panDeg, tiltDeg, speed)
	}
	return err
}

// isInvalidPosition — ONVIF-ошибка «недопустимая позиция/аргумент».
func isInvalidPosition(data []byte) bool {
	return bytes.Contains(data, []byte("InvalidPosition")) ||
		bytes.Contains(data, []byte("InvalidArgVal"))
}

func (p *PTZServiceClient) usesContinuous(ip string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.continuous[ip]
}

func (p *PTZServiceClient) setContinuous(ip string, v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.continuous[ip] = v
}

// ContinuousStep — принудительный шаг через непрерывное движение.
//
// Нужен камерам, про которые владелец заранее знает, что относительный шаг
// они не понимают (режим continuous в карточке), — без первого неудачного
// запроса и переключения.
func (p *PTZServiceClient) ContinuousStep(ctx context.Context, ip, username, password string,
	panDeg, tiltDeg, speed float64,
) error {
	panDeg = clampPTZ(panDeg, -180, 180)
	tiltDeg = clampPTZ(tiltDeg, -90, 90)
	speed = clampPTZ(speed, 0.05, 1)
	if speed == 0 {
		speed = 0.5
	}
	p.setContinuous(ip, true)
	return p.moveContinuous(ctx, ip, username, password, panDeg, tiltDeg, speed)
}

// moveContinuous переводит шаг в градусах в непрерывное движение с
// таймером остановки.
//
// Скорость в ONVIF — доля от максимальной, и её градусы зависят от модели.
// Для V380 замерено: при скорости 0.3 камера проходит около 30°/с, то есть
// примерно 100°/с на единицу скорости. Точность здесь не критична: трекер
// всё равно поправляет положение по кадру каждый такт.
func (p *PTZServiceClient) moveContinuous(ctx context.Context, ip, username, password string,
	panDeg, tiltDeg, speed float64,
) error {
	degPerSec := 100.0 * speed
	deg := math.Max(math.Abs(panDeg), math.Abs(tiltDeg))
	if deg <= 0 || degPerSec <= 0 {
		return nil
	}
	dur := time.Duration(deg / degPerSec * float64(time.Second))
	if dur < 60*time.Millisecond {
		dur = 60 * time.Millisecond
	}
	if dur > 3*time.Second {
		dur = 3 * time.Second
	}
	panV := 0.0
	if panDeg != 0 {
		panV = math.Copysign(speed, panDeg)
	}
	tiltV := 0.0
	if tiltDeg != 0 {
		tiltV = math.Copysign(speed, tiltDeg)
	}
	return p.Move(ctx, ip, username, password, panV, tiltV, 0, dur)
}

// RelativeZoom смещает зум на долю generic-пространства (0..1).
//
// Отдельный вызов, а не поле в RelativeMove: не все камеры принимают Zoom
// в Translation вместе с PanTilt, а по одному зуму команда одинаково
// понятна всем. Проверено на Vivotek SD9364: RelativeMove с
// TranslationGenericSpace двигает мотор зума.
func (p *PTZServiceClient) RelativeZoom(ctx context.Context, ip, username, password string,
	delta, speed float64,
) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	delta = clampPTZ(delta, -1, 1)
	speed = clampPTZ(speed, 0.05, 1)
	if speed == 0 {
		speed = 0.5
	}

	body := fmt.Sprintf(
		`<RelativeMove xmlns="http://www.onvif.org/ver20/ptz/wsdl">
                   <ProfileToken>%s</ProfileToken>
                   <Translation>
                     <PanTilt x="0" y="0" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/SphericalTranslationSpaceDegrees"/>
                     <Zoom x="%.4f" space="http://www.onvif.org/ver10/tptz/ZoomSpaces/TranslationGenericSpace"/>
                   </Translation>
                   <Speed>
                     <PanTilt x="%.3f" y="%.3f" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/GenericSpeedSpace"/>
                     <Zoom x="%.3f" space="http://www.onvif.org/ver10/tptz/ZoomSpaces/ZoomGenericSpeedSpace"/>
                   </Speed>
                 </RelativeMove>`,
		dev.MediaProfileToken, delta, speed, speed, speed)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/RelativeMove", body)
	return err
}

// AbsoluteMove наводит камеру в точку в generic-пространстве (-1..1).
//
// Совпадает с координатами GetStatus, поэтому удобно для возврата в
// известную позицию без пресета. zoom < 0 означает «зум не менять».
func (p *PTZServiceClient) AbsoluteMove(ctx context.Context, ip, username, password string,
	pan, tilt, zoom, speed float64,
) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	pan = clampPTZ(pan, -1, 1)
	tilt = clampPTZ(tilt, -1, 1)
	speed = clampPTZ(speed, 0.05, 1)
	if speed == 0 {
		speed = 0.5
	}

	zoomXML := ""
	if zoom >= 0 {
		zoomXML = fmt.Sprintf(
			`<Zoom x="%.5f" space="http://www.onvif.org/ver10/tptz/ZoomSpaces/PositionGenericSpace"/>`,
			clampPTZ(zoom, 0, 1))
	}

	body := fmt.Sprintf(
		`<AbsoluteMove xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		   <Position>
		     <PanTilt x="%.5f" y="%.5f" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/PositionGenericSpace"/>
		     %s
		   </Position>
		   <Speed>
		     <PanTilt x="%.3f" y="%.3f" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/GenericSpeedSpace"/>
		   </Speed>
		 </AbsoluteMove>`,
		dev.MediaProfileToken, pan, tilt, zoomXML, speed, speed)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/AbsoluteMove", body)
	return err
}

// SetPreset сохраняет текущее положение под именем и возвращает токен.
func (p *PTZServiceClient) SetPreset(ctx context.Context, ip, username, password, name string) (string, error) {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return "", err
	}

	body := fmt.Sprintf(
		`<SetPreset xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		   <PresetName>%s</PresetName>
		 </SetPreset>`,
		dev.MediaProfileToken, xmlEscape(name))

	data, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/SetPreset", body)
	if err != nil {
		return "", err
	}

	token := firstElementText(data, "PresetToken")
	if token == "" {
		// Камера сохранила позицию, но токен не вернула — назвать пресет
		// для перехода нечем. Это ошибка, а не «успех без ответа».
		return "", fmt.Errorf("камера не вернула токен пресета")
	}
	return token, nil
}

// RemovePreset удаляет сохранённую позицию.
func (p *PTZServiceClient) RemovePreset(ctx context.Context, ip, username, password, token string) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	body := fmt.Sprintf(
		`<RemovePreset xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		   <PresetToken>%s</PresetToken>
		 </RemovePreset>`,
		dev.MediaProfileToken, xmlEscape(token))

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/RemovePreset", body)
	return err
}

// SetHomePosition запоминает текущее положение как «домашнее».
func (p *PTZServiceClient) SetHomePosition(ctx context.Context, ip, username, password string) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	body := fmt.Sprintf(
		`<SetHomePosition xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		 </SetHomePosition>`, dev.MediaProfileToken)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/SetHomePosition", body)
	return err
}

// GoHome переводит камеру в домашнее положение.
func (p *PTZServiceClient) GoHome(ctx context.Context, ip, username, password string) error {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return err
	}

	body := fmt.Sprintf(
		`<GoHome xmlns="http://www.onvif.org/ver20/ptz/wsdl">
		   <ProfileToken>%s</ProfileToken>
		 </GoHome>`, dev.MediaProfileToken)

	_, err = p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/GoHome", body)
	return err
}

// GetPresets возвращает список сохранённых позиций (может быть пустым).
func (p *PTZServiceClient) GetPresets(ctx context.Context, ip, username, password string) ([]PTZPreset, error) {
	dev, err := p.resolveTokens(ctx, ip, username, password)
	if err != nil {
		return nil, err
	}

	body := fmt.Sprintf(
		`<GetPresets xmlns="http://www.onvif.org/ver20/ptz/wsdl"><ProfileToken>%s</ProfileToken></GetPresets>`,
		dev.MediaProfileToken)
	data, err := p.call(ctx, ip, username, password, "ptz_service",
		"http://www.onvif.org/ver20/ptz/wsdl/GetPresets", body)
	if err != nil {
		return nil, err
	}

	presets := []PTZPreset{}
	for _, m := range rePreset.FindAllSubmatch(data, -1) {
		presets = append(presets, PTZPreset{
			Token: string(m[1]),
			Name:  string(m[2]),
		})
	}
	return presets, nil
}

// PTZPreset — сохранённая позиция камеры.
type PTZPreset struct {
	Token string `json:"token"`
	Name  string `json:"name"`
}

// --- вспомогательные функции разбора XML ---

var (
	reToken  = regexp.MustCompile(`token="([^"]+)"`)
	rePreset = regexp.MustCompile(`(?s)<(?:tt:)?Preset\s+token="([^"]*)"[^>]*>.*?<(?:tt:)?Name>([^<]*)</`)
)

// firstTokenMatching возвращает первый token="..." из ответа, прошедший фильтр.
func firstTokenMatching(data []byte, accept func(string) bool) string {
	for _, m := range reToken.FindAllSubmatch(data, -1) {
		if t := string(m[1]); accept(t) {
			return t
		}
	}
	return ""
}

// parseAttrFloat извлекает значение атрибута у элемента, например
// из <tt:PanTilt x="-0.5" y="0.2"/> берёт x.
func parseAttrFloat(data []byte, element, attr string) float64 {
	re := regexp.MustCompile(`<(?:[a-zA-Z0-9]+:)?` + element + `\s[^>]*` + attr + `="([-0-9.eE+]+)"`)
	m := re.FindSubmatch(data)
	if m == nil {
		return 0
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		return 0
	}
	return v
}

// firstElementText достаёт текст первого элемента с таким именем.
func firstElementText(data []byte, element string) string {
	re := regexp.MustCompile(`<(?:[a-zA-Z0-9]+:)?` + element + `[^>]*>([^<]*)<`)
	m := re.FindSubmatch(data)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(string(m[1]))
}

// clampPTZ ограничивает значение диапазоном.
func clampPTZ(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// extractFaultReason вытаскивает текст ошибки из SOAP Fault.
func extractFaultReason(data []byte) string {
	re := regexp.MustCompile(`(?s)<(?:[a-zA-Z0-9]+:)?Text[^>]*>([^<]+)<`)
	if m := re.FindSubmatch(data); m != nil {
		return string(m[1])
	}
	return "unknown fault"
}
