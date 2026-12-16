package platform

// D17 日志脱敏：统一日志器与字符串脱敏规则，保护令牌、密码、密钥与凭据
// （06部署恢复监控与验收 §3：日志排除密钥和令牌）。各服务入口用 NewLogger
// 代替裸 slog 构造，敏感字段在写入前替换为 [REDACTED]。

import (
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// sensitiveKeySet 是判定为凭据的日志字段名（小写匹配，命中即脱敏）。
var sensitiveKeySet = map[string]bool{
	"token": true, "password": true, "passwd": true, "secret": true,
	"credential": true, "credentials": true, "authorization": true,
	"apikey": true, "api_key": true, "privatekey": true, "clientkey": true,
	"accesskey": true, "admin_token": true, "admin_tokens": true,
}

// sensitiveKey 判定日志字段名是否含凭据：字段名全小写后命中集合即脱敏。
func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	if sensitiveKeySet[lower] {
		return true
	}
	// 后缀匹配：xxxToken / xxxSecret / xxxKey 等命名。
	for suffix := range sensitiveKeySet {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// redactAttr 是日志 ReplaceAttr：敏感字段值替换为占位符。
func redactAttr(_ []string, a slog.Attr) slog.Attr {
	if sensitiveKey(a.Key) {
		a.Value = slog.StringValue("[REDACTED]")
	}
	return a
}

// NewLogger 构造带脱敏规则的 JSON 日志器（service 标签标注进程身份）。
func NewLogger(service string) *slog.Logger {
	handler := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: redactAttr})
	return slog.New(handler).With("service", service)
}

// bearerTokenRE 匹配 Bearer/Basic 认证令牌（不含引号与空白）。
var bearerTokenRE = regexp.MustCompile(`(?i)\b(Bearer|Basic|Token)\s+[^\s",;]+`)

// keyValueRE 匹配形如 token=xxx / secret: xxx / apiKey=xxx 的凭据片段。
var keyValueRE = regexp.MustCompile(`(?i)\b(token|password|passwd|secret|apikey|api[_-]?key|credential|authorization|privatekey)(\s*[:=]\s*)[^\s",;]+`)

// Redact 对自由文本做凭据脱敏（日志消息、错误信息入口用），返回安全字符串。
func Redact(s string) string {
	s = bearerTokenRE.ReplaceAllString(s, "$1 [REDACTED]")
	s = keyValueRE.ReplaceAllString(s, "${1}${2}[REDACTED]")
	return s
}
