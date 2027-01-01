package ws

import (
	"flatnasgo-backend/middleware"
)

// validateJWT 验证 JWT token，返回 username。
// 批次 B：与 HTTP 共用校验（含登出注销名单）。
func validateJWT(tokenStr string) (string, bool) {
	id, ok := middleware.ValidateTokenString(tokenStr, "ws")
	if !ok {
		return "", false
	}
	return id.Username, true
}
