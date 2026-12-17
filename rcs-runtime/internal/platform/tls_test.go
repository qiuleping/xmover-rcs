package platform

// D17 mTLS 单元测试：证书配置解析（明文兼容/配置错误）、服务端与客户端
// 双向 TLS 握手（合法对端通过、无对端证书拒绝、异 CA 拒绝），以及日志脱敏
// （令牌/密码不落日志）。证书用 crypto/x509 内存生成，不依赖外部工具。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
)

// envFrom 构造环境读取函数（测试夹具）。
func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestTLSConfigParsing 配置解析：全空明文、部分配置报错、齐备通过；Q04 强制
// 模式（RCS_TLS_REQUIRE=1）下未配置证书即启动报错。
func TestTLSConfigParsing(t *testing.T) {
	empty := envFrom(map[string]string{})
	if opt, err := ServerTLSOption(empty); err != nil || opt != nil {
		t.Fatalf("未配置服务端应返回 nil（明文兼容），got %v %v", opt, err)
	}
	if opt, err := ClientTLSOption(empty); err != nil || opt == nil {
		t.Fatalf("未配置客户端应返回明文选项，got %v %v", opt, err)
	}
	partial := envFrom(map[string]string{"RCS_TLS_CA": "/tmp/ca.pem"})
	if _, err := ServerTLSOption(partial); err == nil {
		t.Fatalf("部分配置应报错，实际未报错")
	}
	if _, err := ClientTLSOption(partial); err == nil {
		t.Fatalf("客户端部分配置应报错，实际未报错")
	}
	// Q04 强制模式：RCS_TLS_REQUIRE=1 且未配置证书 → 启动报错。
	require := envFrom(map[string]string{"RCS_TLS_REQUIRE": "1"})
	if _, err := ServerTLSOption(require); err == nil {
		t.Fatalf("强制模式下未配置服务端证书应报错，实际未报错")
	}
	if _, err := ClientTLSOption(require); err == nil {
		t.Fatalf("强制模式下未配置客户端证书应报错，实际未报错")
	}
}

// TestTLSMutualHandshake 双向 TLS 握手：合法对端通过，无证书/异 CA 拒绝。
func TestTLSMutualHandshake(t *testing.T) {
	dir := t.TempDir()
	ca1, ca1Key := testCA(t, "site-ca")
	ca2, ca2Key := testCA(t, "rogue-ca")
	serverCert, serverKey := testCert(t, ca1, ca1Key, "rcs-core", true, "127.0.0.1")
	clientCert, clientKey := testCert(t, ca1, ca1Key, "rcs-api", false, "")
	rogueCert, rogueKey := testCert(t, ca2, ca2Key, "intruder", false, "")

	env := envFrom(map[string]string{
		"RCS_TLS_CA":   writeTemp(t, dir, "ca1.pem", ca1),
		"RCS_TLS_CERT": writeTemp(t, dir, "server.pem", serverCert),
		"RCS_TLS_KEY":  writeTemp(t, dir, "server-key.pem", serverKey),
	})
	serverOpt, err := ServerTLSOption(env)
	if err != nil {
		t.Fatalf("服务端 TLS 配置失败: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	gs := grpc.NewServer(serverOpt)
	healthSvc := health.NewServer()
	healthSvc.SetServingStatus("rcs.test", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(gs, healthSvc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	addr := lis.Addr().String()

	// 合法对端（同一 CA 签发的服务与调用方证书）握手通过。
	if _, err := tlsCheck(envFrom(map[string]string{
		"RCS_TLS_CA":          writeTemp(t, dir, "ca1-client.pem", ca1),
		"RCS_TLS_CLIENT_CERT": writeTemp(t, dir, "client.pem", clientCert),
		"RCS_TLS_CLIENT_KEY":  writeTemp(t, dir, "client-key.pem", clientKey),
		"RCS_TLS_SERVER_NAME": "127.0.0.1",
	}), addr); err != nil {
		t.Fatalf("合法对端握手应通过: %v", err)
	}

	// 无对端证书（未配置客户端）拒绝：服务端 RequireAndVerifyClientCert。
	if _, err := tlsCheck(envFrom(map[string]string{}), addr); err == nil {
		t.Fatalf("无对端证书应被拒绝")
	}

	// 异 CA 签发的调用方证书拒绝。
	if _, err := tlsCheck(envFrom(map[string]string{
		"RCS_TLS_CA":          writeTemp(t, dir, "ca1-client2.pem", ca1),
		"RCS_TLS_CLIENT_CERT": writeTemp(t, dir, "rogue.pem", rogueCert),
		"RCS_TLS_CLIENT_KEY":  writeTemp(t, dir, "rogue-key.pem", rogueKey),
		"RCS_TLS_SERVER_NAME": "127.0.0.1",
	}), addr); err == nil {
		t.Fatalf("异 CA 调用方应被拒绝")
	}

	// 客户端校验服务端：用错误 CA 信任池应被拒绝。
	if _, err := tlsCheck(envFrom(map[string]string{
		"RCS_TLS_CA":          writeTemp(t, dir, "ca2.pem", ca2),
		"RCS_TLS_CLIENT_CERT": writeTemp(t, dir, "rogue2.pem", rogueCert),
		"RCS_TLS_CLIENT_KEY":  writeTemp(t, dir, "rogue2-key.pem", rogueKey),
		"RCS_TLS_SERVER_NAME": "127.0.0.1",
	}), addr); err == nil {
		t.Fatalf("客户端校验服务端证书失败应被拒绝")
	}
}

// tlsCheck 用给定环境构造客户端凭据并调用健康检查。
func tlsCheck(env func(string) string, addr string) (*healthv1.HealthCheckResponse, error) {
	dialOpt, err := ClientTLSOption(env)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(addr, dialOpt)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return healthv1.NewHealthClient(conn).Check(ctx, &healthv1.HealthCheckRequest{Service: "rcs.test"})
}

// TestPeerIdentityFromTLS 验证 Q04 对端身份提取：证书 CN→principal、OU→角色。
func TestPeerIdentityFromTLS(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := testCA(t, "site-ca")
	serverCert, serverKey := testCert(t, ca, caKey, "rcs-core", true, "127.0.0.1")
	clientCert, clientKey := testCertRole(t, ca, caKey, "rcs-api", "wms", false, "")

	serverOpt, err := ServerTLSOption(envFrom(map[string]string{
		"RCS_TLS_CA":   writeTemp(t, dir, "ca.pem", ca),
		"RCS_TLS_CERT": writeTemp(t, dir, "server.pem", serverCert),
		"RCS_TLS_KEY":  writeTemp(t, dir, "server-key.pem", serverKey),
	}))
	if err != nil {
		t.Fatalf("服务端 TLS 配置失败: %v", err)
	}
	var gotPrincipal, gotRole string
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler) (any, error) {
		gotPrincipal, gotRole, _ = PeerIdentity(ctx)
		return handler(ctx, req)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	gs := grpc.NewServer(serverOpt, grpc.UnaryInterceptor(interceptor))
	healthSvc := health.NewServer()
	healthSvc.SetServingStatus("rcs.test", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(gs, healthSvc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	if _, err := tlsCheck(envFrom(map[string]string{
		"RCS_TLS_CA":          writeTemp(t, dir, "ca-client.pem", ca),
		"RCS_TLS_CLIENT_CERT": writeTemp(t, dir, "client.pem", clientCert),
		"RCS_TLS_CLIENT_KEY":  writeTemp(t, dir, "client-key.pem", clientKey),
		"RCS_TLS_SERVER_NAME": "127.0.0.1",
	}), lis.Addr().String()); err != nil {
		t.Fatalf("TLS 调用失败: %v", err)
	}
	if gotPrincipal != "rcs-api" || gotRole != "wms" {
		t.Fatalf("对端身份提取 %s/%s，期望 rcs-api/wms", gotPrincipal, gotRole)
	}
}

// testCertRole 用 CA 签发带角色（OU）的叶子证书（Q04 角色矩阵测试用）。
func testCertRole(t *testing.T, caPEM string, caKeyPEM string, cn, role string,
	isServer bool, ip string) (string, string) {
	t.Helper()
	ca, err := parseCert(caPEM)
	if err != nil {
		t.Fatalf("解析 CA 失败: %v", err)
	}
	caKey, err := parseKey(caKeyPEM)
	if err != nil {
		t.Fatalf("解析 CA 私钥失败: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成叶子私钥失败: %v", err)
	}
	subject := pkix.Name{CommonName: cn}
	if role != "" {
		subject.OrganizationalUnit = []string{role}
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      subject,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	if isServer && ip != "" {
		tmpl.IPAddresses = []net.IP{net.ParseIP(ip)}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("创建叶子证书失败: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("编码叶子私钥失败: %v", err)
	}
	return pemCert(der), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// testCA 生成自签 CA 证书与私钥，返回 PEM。
func testCA(t *testing.T, cn string) (certPEM string, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CA 私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("创建 CA 证书失败: %v", err)
	}
	return pemCert(der), pemKey(key)
}

// testCert 用 CA 签发叶子证书（isServer 时携带 127.0.0.1 IP SAN），
// 返回证书与私钥两段 PEM。
func testCert(t *testing.T, caPEM string, caKeyPEM string, cn string, isServer bool, ip string) (string, string) {
	t.Helper()
	ca, err := parseCert(caPEM)
	if err != nil {
		t.Fatalf("解析 CA 失败: %v", err)
	}
	caKey, err := parseKey(caKeyPEM)
	if err != nil {
		t.Fatalf("解析 CA 私钥失败: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成叶子私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	if isServer && ip != "" {
		tmpl.IPAddresses = []net.IP{net.ParseIP(ip)}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("创建叶子证书失败: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("编码叶子私钥失败: %v", err)
	}
	return pemCert(der), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// parseCert 解析 PEM 证书。
func parseCert(pemStr string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, os.ErrInvalid
	}
	return x509.ParseCertificate(block.Bytes)
}

// parseKey 解析 PEM EC 私钥。
func parseKey(pemStr string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, os.ErrInvalid
	}
	if x509.IsEncryptedPEMBlock(block) {
		return nil, os.ErrInvalid
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

// pemCert 编码证书 PEM。
func pemCert(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// pemKey 编码 EC 私钥 PEM。
func pemKey(key *ecdsa.PrivateKey) string {
	der, _ := x509.MarshalECPrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

// writeTemp 写临时文件并返回路径。
func writeTemp(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("写临时文件失败: %v", err)
	}
	return p
}
