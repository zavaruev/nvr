package cameraevents

import (
	"net"
	"strconv"
	"strings"

	"github.com/nvr/backend/internal/domain"
)

// cameraHTTPHost отделяет имя хоста или IP от RTSP-порта, который часто хранится
// в cam.IP на установках за NAT (например cam.example.com:11554). Без этого HTTP,
// WebSocket и ONVIF-клиенты пытались подключиться к RTSP-порту вместо HTTP.
func cameraHTTPHost(rawIP string) string {
	rawIP = strings.TrimSpace(rawIP)
	if rawIP == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(rawIP); err == nil && h != "" {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(rawIP, "[]")
}

// cameraHTTPPort возвращает действующий HTTP/ONVIF-порт (0 означает порт 80).
func cameraHTTPPort(customPort int) int {
	if customPort > 0 && customPort <= 65535 {
		return customPort
	}
	return 80
}

// cameraHTTPHostPort собирает host или host:port для HTTP/ONVIF-URL.
// Для стандартного порта 80 порт не дописывается, чтобы адреса оставались в
// привычном виде, как на локальных камерах.
func cameraHTTPHostPort(cam domain.Camera, customPort int) string {
	host := cameraHTTPHost(cam.IP)
	if host == "" {
		return ""
	}
	port := cameraHTTPPort(customPort)
	if port == 80 {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// cameraHTTPDialAddr всегда возвращает пару host:port для TCP-подключения
// (например, net.Dialer или WebSocket Origin у OpenIPC).
func cameraHTTPDialAddr(cam domain.Camera, customPort int) string {
	host := cameraHTTPHost(cam.IP)
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(cameraHTTPPort(customPort)))
}
