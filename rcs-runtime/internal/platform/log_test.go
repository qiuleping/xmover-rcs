package platform

// D17 日志脱敏单元测试：敏感字段名与自由文本中的令牌、密码被替换为占位符，
// 站点 ID 等业务字段保持原样（06部署恢复监控与验收 §3 日志排除密钥和令牌）。

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestSensitiveKey 敏感字段名判定。
func TestSensitiveKey(t *testing.T) {
	for _, key := range []string{"token", "password", "apiKey", "admin_tokens", "secret", "authorization"} {
		if !sensitiveKey(key) {
			t.Errorf("字段 %s 应判为敏感", key)
		}
	}
	for _, key := range []string{"siteId", "taskId", "requestId", "state", "action"} {
		if sensitiveKey(key) {
			t.Errorf("字段 %s 不应判为敏感", key)
		}
	}
}

// TestLoggerRedactsTokens 日志写入令牌/密码字段应脱敏，业务字段保留。
func TestLoggerRedactsTokens(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: redactAttr}))
	logger.Info("request", "token", "tk-secret-abc", "password", "pw-123", "siteId", "site-a")
	out := buf.String()
	for _, leaked := range []string{"tk-secret-abc", "pw-123"} {
		if strings.Contains(out, leaked) {
			t.Errorf("日志泄漏敏感值 %s: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Errorf("日志应包含脱敏占位符: %s", out)
	}
	if !strings.Contains(out, "site-a") {
		t.Errorf("业务字段 siteId 应保留: %s", out)
	}
}

// TestRedact 自由文本脱敏：Bearer 令牌与键值凭据替换为占位符。
func TestRedact(t *testing.T) {
	in := "Authorization: Bearer abc123def, token=xyz789, secret=top-secret"
	out := Redact(in)
	for _, leaked := range []string{"abc123def", "xyz789", "top-secret"} {
		if strings.Contains(out, leaked) {
			t.Errorf("脱敏后仍泄漏 %s: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Errorf("脱敏应替换为占位符: %s", out)
	}
}
