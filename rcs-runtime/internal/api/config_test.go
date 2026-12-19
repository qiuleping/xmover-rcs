package api

// 22 契约：控制台令牌支持可选可读主体（token:siteId:principalName）。

import "testing"

func TestParseConsoleTokens(t *testing.T) {
	tokens := parseConsoleTokens(" t1:site-a ; t2:site-a:alice ; t3:site-b: bob ; bad ; :site-c ; t4:")
	if len(tokens) != 3 {
		t.Fatalf("应解析 3 条合法令牌，实际 %+v", tokens)
	}
	if got := tokens["t1"]; got.SiteID != "site-a" || got.PrincipalID != "" {
		t.Fatalf("两段格式应只登记站点: %+v", got)
	}
	if got := tokens["t2"]; got.SiteID != "site-a" || got.PrincipalID != "alice" {
		t.Fatalf("三段格式应登记可读主体: %+v", got)
	}
	if got := tokens["t3"]; got.SiteID != "site-b" || got.PrincipalID != "bob" {
		t.Fatalf("主体名应去空白: %+v", got)
	}
	if consoleCredentialPrincipal("t1", tokens["t1"]) != consolePrincipal("t1") {
		t.Fatalf("未配置主体应回退令牌哈希身份")
	}
	if got := consoleCredentialPrincipal("t2", tokens["t2"]); got != "alice" {
		t.Fatalf("配置主体应原样返回，实际 %s", got)
	}
}
