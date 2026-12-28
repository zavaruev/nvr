package domain

import "strings"

// CameraMCPKey — ключ в cameras.settings, под которым хранится токен MCP
// камеры (mjmcp_…).
//
// Токен — секрет: он даёт смотреть глазами камеры и, если у неё есть
// моторизованная голова, поворачивать её и просить следить за человеком.
// Поэтому наружу (в ответах API) он не отдаётся: там остаётся только
// признак has_mcp_token — так же, как с паролем камеры.
const CameraMCPKey = "mcp_token"

// CameraMCPToken читает токен MCP камеры из её настроек.
//
// Пустая строка означает «MCP на камере не настроен нашим сервером»: сам
// токен мог быть выпущен кем-то вручную, но тогда сервер о нём не знает и
// не использует его.
func CameraMCPToken(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	t, _ := settings[CameraMCPKey].(string)
	return strings.TrimSpace(t)
}
