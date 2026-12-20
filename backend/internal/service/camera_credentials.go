package service

import (
	"net"
	"regexp"
	"strings"
)

// RTSPPasswordMask — строка-заглушка, которой подменяется пароль в RTSP-ссылках
// при отдаче клиентам и в полях редактирования. Пять звёздочек вместо пустой
// строки показывают оператору, что пароль задан, не раскрывая его значение.
const RTSPPasswordMask = "*****"

// rtspParamPassRe ловит пароль в параметрах пути или query-строки
// («password=...», «passwd=...», «pwd=...» после ?, &, ;, / или начала строки).
var rtspParamPassRe = regexp.MustCompile(`(?i)((?:^|[?&;/])(?:password|passwd|pwd)=)([^&;#?\s]+)`)

// splitRTSPAuthority делит rtsp(s)://-ссылку на схему, блок authority
// (до первого /, ?, #) и остаток (путь/query/fragment).
//
// Разбор строкой вместо url.Parse нужен намеренно: url.URL.String()
// перекодирует путь и параметры, что ломает нестандартные URL камер
// вроде «.../user=admin&password=...&stream=0.sdp?».
func splitRTSPAuthority(raw string) (scheme, authority, tail string, ok bool) {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "rtsp://"):
		scheme = raw[:len("rtsp://")]
	case strings.HasPrefix(lower, "rtsps://"):
		scheme = raw[:len("rtsps://")]
	default:
		return "", "", "", false
	}

	rest := raw[len(scheme):]
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		return scheme, rest[:idx], rest[idx:], true
	}
	return scheme, rest, "", true
}

// MaskRTSPURL заменяет встроенный в RTSP-адрес пароль на RTSPPasswordMask.
// Поддерживает оба встречающихся на камерах формата: user:pass@host и
// параметры password=/passwd=/pwd= в пути или query-строке.
func MaskRTSPURL(raw string) string {
	if raw == "" {
		return ""
	}
	if scheme, auth, tail, ok := splitRTSPAuthority(raw); ok {
		if at := strings.LastIndex(auth, "@"); at >= 0 {
			userinfo, host := auth[:at], auth[at:]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				raw = scheme + userinfo[:colon+1] + RTSPPasswordMask + host + tail
			}
		}
	}
	return rtspParamPassRe.ReplaceAllString(raw, "${1}"+RTSPPasswordMask)
}

// ExtractRTSPPassword извлекает пароль из RTSP-адреса, если он задан и не
// равен маске RTSPPasswordMask. Возвращает пустую строку, если пароля нет.
func ExtractRTSPPassword(raw string) string {
	if raw == "" {
		return ""
	}
	if _, auth, _, ok := splitRTSPAuthority(raw); ok {
		if at := strings.LastIndex(auth, "@"); at >= 0 {
			userinfo := auth[:at]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				pass := userinfo[colon+1:]
				if pass != "" && pass != RTSPPasswordMask {
					return pass
				}
			}
		}
	}
	if m := rtspParamPassRe.FindStringSubmatch(raw); len(m) == 3 && m[2] != RTSPPasswordMask {
		return m[2]
	}
	return ""
}

// ExtractCameraRTSPPassword возвращает первый непустой незамаскированный
// пароль из списка адресов потоков камеры.
func ExtractCameraRTSPPassword(urls ...string) string {
	for _, u := range urls {
		if p := ExtractRTSPPassword(u); p != "" {
			return p
		}
	}
	return ""
}

// rewriteRTSPPassword заменяет встроенный пароль в RTSP-ссылке на secret.
// Если onlyMasked=true, подмена выполняется только там, где сейчас стоит маска
// RTSPPasswordMask; иначе заменяется любой существующий пароль в ссылке.
func rewriteRTSPPassword(raw, secret string, onlyMasked bool) string {
	if raw == "" || secret == "" || secret == RTSPPasswordMask {
		return raw
	}

	out := raw
	if scheme, auth, tail, ok := splitRTSPAuthority(out); ok {
		if at := strings.LastIndex(auth, "@"); at >= 0 {
			userinfo, host := auth[:at], auth[at:]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				if !onlyMasked || userinfo[colon+1:] == RTSPPasswordMask {
					out = scheme + userinfo[:colon+1] + secret + host + tail
				}
			}
		}
	}
	out = rtspParamPassRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := rtspParamPassRe.FindStringSubmatch(match)
		if len(sub) == 3 && (!onlyMasked || sub[2] == RTSPPasswordMask) {
			return sub[1] + secret
		}
		return match
	})
	return out
}

// RestoreMaskedRTSPPassword подставляет прежний пароль вместо маски *****
// при сохранении или проверке потока существующей камеры.
//
// Без этого изменение порта или пути в окне редактирования перезаписало бы
// настоящий пароль в БД буквальными звёздочками, и поток сразу бы упал с 401.
// Если оператор заменил ***** на новый пароль — адрес возвращается без изменений.
func RestoreMaskedRTSPPassword(newURL, oldURL, fallbackPassword string) string {
	newURL = strings.TrimSpace(newURL)
	if newURL == "" || !strings.Contains(newURL, RTSPPasswordMask) {
		return newURL
	}

	secret := ExtractRTSPPassword(oldURL)
	if secret == "" && fallbackPassword != "" && fallbackPassword != RTSPPasswordMask {
		secret = fallbackPassword
	}
	if secret == "" {
		return newURL
	}

	return rewriteRTSPPassword(newURL, secret, true)
}

// ReplaceRTSPPassword заменяет существующий встроенный пароль в RTSP-ссылке
// (userinfo или параметр password=/passwd=/pwd=) на newPassword.
//
// Нужна, когда оператор меняет пароль в отдельном поле «Пароль», не трогая
// сами поля потоков, либо проверяет поток с новым паролем и маской ***** в URL.
func ReplaceRTSPPassword(raw, newPassword string) string {
	return rewriteRTSPPassword(strings.TrimSpace(raw), newPassword, false)
}

// rtspHostPort извлекает хост и порт из authority RTSP-ссылки через
// splitRTSPAuthority: так незакодированные спецсимволы в пароле (вроде % или @)
// не ломают разбор адреса, в отличие от url.Parse.
func rtspHostPort(raw string) (host, port string, ok bool) {
	scheme, auth, _, parsed := splitRTSPAuthority(strings.TrimSpace(raw))
	if !parsed || auth == "" {
		return "", "", false
	}
	if at := strings.LastIndex(auth, "@"); at >= 0 {
		auth = auth[at+1:]
	}
	if auth == "" {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(auth); err == nil {
		host = h
		port = p
	} else {
		host = strings.Trim(auth, "[]")
	}
	if host == "" {
		return "", "", false
	}
	if port == "" {
		if strings.EqualFold(scheme, "rtsps://") {
			port = "322"
		} else {
			port = "554"
		}
	}
	return strings.ToLower(host), port, true
}

// SameRTSPHostPort проверяет, указывают ли две RTSP-ссылки на один и тот же
// host:port. Используется при проверке замаскированного URL без camera_id, если
// оператор изменил только путь потока.
func SameRTSPHostPort(urlA, urlB string) bool {
	hostA, portA, okA := rtspHostPort(urlA)
	hostB, portB, okB := rtspHostPort(urlB)
	if !okA || !okB {
		return false
	}
	return hostA == hostB && portA == portB
}
