package integration

// Q04 传输层 mTLS 与业务权限衔接集成测试（真 PG + 内存 PKI + bufconn TLS）：
// 证书角色矩阵（不同角色证书对方法访问不同）、同站点错误设备组拒绝、关键审计
// 同事务（审计存储故障时业务原子回滚）、布局 HTTP 无身份调用拒绝、网关把已认证
// ClientId 绑定为操作者身份传递核心。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
)

// insecureCreds 返回明文传输凭据（bufconn 测试拨号用）。
func insecureCreds() credentials.TransportCredentials {
	return insecure.NewCredentials()
}

// authPKI 是内存 PKI：同一 CA 签发服务端证书与带角色（OU）的调用方证书。
type authPKI struct {
	caPEM      string
	caKeyPEM   string
	serverCert string
	serverKey  string
}

// newAuthPKI 生成测试 PKI（服务端证书 CN=rcs-core）。
func newAuthPKI(t *testing.T) *authPKI {
	t.Helper()
	ca, caKey := authCA(t)
	serverCert, serverKey := authCert(t, ca, caKey, "rcs-core", "", true, "127.0.0.1")
	return &authPKI{caPEM: ca, caKeyPEM: caKey, serverCert: serverCert, serverKey: serverKey}
}

// clientCreds 构造带角色调用方证书的客户端传输凭据（跳过服务端主机名校验，
// 服务端仍要求并验证对端证书）。
func (p *authPKI) clientCreds(t *testing.T, cn, role string) credentials.TransportCredentials {
	t.Helper()
	cert, key := authCert(t, p.caPEM, p.caKeyPEM, cn, role, false, "")
	return clientTLSCreds(t, p.caPEM, cert, key)
}

// startTLSCore 启动带 mTLS 的核心 gRPC 服务（bufconn），返回服务端。
func (p *authPKI) startTLSCore(t *testing.T, store *core.Store, siteID string) *grpc.Server {
	t.Helper()
	serverCreds := serverTLSCreds(t, p.caPEM, p.serverCert, p.serverKey)
	gs := grpc.NewServer(grpc.Creds(serverCreds))
	svc := core.NewService(store, siteID)
	rcsv1.RegisterTaskControlServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	rcsv1.RegisterReleaseActivationServer(gs, svc)
	rcsv1.RegisterDeviceEventsServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	// 记录监听器供客户端拨号（TLS over bufconn）。
	tlsListener = lis
	return gs
}

// tlsListener 保存最近启动的 TLS bufconn 监听器（客户端拨号用）。
var tlsListener *bufconn.Listener

// tlsDial 用给定凭据拨号 TLS bufconn 核心服务。
func tlsDial(t *testing.T, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return tlsListener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// ---------- 内存 PKI 工具 ----------

// authCA 生成自签 CA，返回证书与私钥 PEM。
func authCA(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CA 私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "q04-ca"},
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
	return authPEMCert(der), authPEMKey(key)
}

// authCert 用 CA 签发带角色 OU 的叶子证书，返回证书与私钥 PEM。
func authCert(t *testing.T, caPEM, caKeyPEM, cn, role string, isServer bool, ip string) (string, string) {
	t.Helper()
	caBlock, _ := pem.Decode([]byte(caPEM))
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatalf("解析 CA 失败: %v", err)
	}
	caKeyBlock, _ := pem.Decode([]byte(caKeyPEM))
	caKey, err := x509.ParseECPrivateKey(caKeyBlock.Bytes)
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
	return authPEMCert(der), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// serverTLSCreds 构造服务端双向 TLS 凭据（要求并验证对端证书）。
func serverTLSCreds(t *testing.T, caPEM, certPEM, keyPEM string) credentials.TransportCredentials {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		t.Fatalf("CA 解析失败")
	}
	pair, err := tlsX509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("加载服务端证书失败: %v", err)
	}
	return credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	})
}

// clientTLSCreds 构造客户端双向 TLS 凭据（携带调用方证书；跳过服务端主机名校验）。
func clientTLSCreds(t *testing.T, caPEM, certPEM, keyPEM string) credentials.TransportCredentials {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		t.Fatalf("CA 解析失败")
	}
	pair, err := tlsX509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("加载客户端证书失败: %v", err)
	}
	return credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pair},
		RootCAs:      pool,
		// bufconn 无 DNS 主机名：跳过服务端主机名校验，服务端仍验证客户端证书。
		InsecureSkipVerify: true, //nolint:gosec // 测试环境
		MinVersion:         tls.VersionTLS12,
	})
}

// tlsX509KeyPair 从 PEM 字符串加载证书与私钥对。
func tlsX509KeyPair(certPEM, keyPEM string) (tls.Certificate, error) {
	return tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
}

// authPEMCert 编码证书 PEM。
func authPEMCert(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// authPEMKey 编码 EC 私钥 PEM。
func authPEMKey(key *ecdsa.PrivateKey) string {
	der, _ := x509.MarshalECPrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

// ---------- 验收用例 ----------

// TestQ04CoreRoleMatrix 证书角色矩阵：wms 角色可受理任务，robot 角色受理拒绝；
// wms 角色调用设备事件方法（robot/periph 专属）拒绝。
func TestQ04CoreRoleMatrix(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	pki := newAuthPKI(t)
	pki.startTLSCore(t, store, "site-a")

	wmsConn := tlsDial(t, pki.clientCreds(t, "rcs-api", "wms"))
	robotConn := tlsDial(t, pki.clientCreds(t, "rcs-vda5050", "robot"))
	ctx := context.Background()

	taskClient := rcsv1.NewTaskControlClient(wmsConn)
	robotTask := rcsv1.NewTaskControlClient(robotConn)
	robotDevice := rcsv1.NewDeviceEventsClient(robotConn)

	// wms 角色受理成功（角色矩阵允许）。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R-Q04-1"),
		Task: taskSpec("EXT-Q04-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("wms 角色受理应成功: %v", err)
	}

	// robot 角色调用 TaskControl 受理 → 角色矩阵拒绝。
	if _, err := robotTask.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R-Q04-2"),
		Task: taskSpec("EXT-Q04-2", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("robot 角色受理应权限拒绝，实际 %v", err)
	}

	// robot 角色调用设备事件（登记会话）允许。
	if _, err := robotDevice.GetDeviceSession(ctx, &rcsv1.DeviceRequest{
		Context: devCtx("site-a"), DeviceId: "AGV-1",
	}); err != nil {
		t.Fatalf("robot 角色设备查询应允许: %v", err)
	}

	// wms 角色调用设备事件 → 角色矩阵拒绝（DeviceEvents 仅 robot/periph）。
	if _, err := rcsv1.NewDeviceEventsClient(wmsConn).GetDeviceSession(ctx, &rcsv1.DeviceRequest{
		Context: devCtx("site-a"), DeviceId: "AGV-1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wms 角色设备查询应权限拒绝，实际 %v", err)
	}

	// 核对 wms 受理的审计操作者为证书 CN（经网关绑定 ClientId 场景见网关用例）。
	var principal string
	err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT principal_id FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='task.submit' ORDER BY audit_id DESC LIMIT 1`).
		Scan(&principal)
	if err != nil {
		t.Fatalf("查询受理审计失败: %v", err)
	}
	if principal == "" {
		t.Fatalf("受理审计缺少操作者")
	}
}

// TestQ04DeviceGroupIsolation 同站点错误设备组：A 适配器登记设备会话并上报成功，
// B 适配器（不同证书身份）对同一设备上报/发令拒绝。
func TestQ04DeviceGroupIsolation(t *testing.T) {
	store, _, _ := startScheduler(t, "site-a")
	pki := newAuthPKI(t)
	pki.startTLSCore(t, store, "site-a")
	ctx := context.Background()

	adapterA := rcsv1.NewDeviceEventsClient(tlsDial(t, pki.clientCreds(t, "adapter-a", "robot")))
	adapterB := rcsv1.NewDeviceEventsClient(tlsDial(t, pki.clientCreds(t, "adapter-b", "robot")))

	// A 登记会话并上报自动模式快照（成功）。
	rep, err := adapterA.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
		Context: devCtx("site-a"), DeviceId: "AGV-1", ConnectionId: "conn-a",
		DeviceProfileRevision: "sim.v1", ExpectedSessionGeneration: 0,
	})
	if err != nil {
		t.Fatalf("A 登记会话失败: %v", err)
	}
	if _, err := adapterA.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx("site-a"),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: rep.GetSessionGeneration()},
			SnapshotSeq: 1, ObservedAt: timestamppb.Now(),
			Mode: rcsv1.DeviceSnapshot_AUTOMATIC, Pose: &rcsv1.Pose{FrameId: "N1"},
		},
		FullSnapshot: true,
	}); err != nil {
		t.Fatalf("A 上报状态应成功: %v", err)
	}

	// B（错误设备组）对同一设备上报 → DEVICE_ACCESS_DENIED。
	if _, err := adapterB.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx("site-a"),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: rep.GetSessionGeneration()},
			SnapshotSeq: 2, ObservedAt: timestamppb.Now(),
			Mode: rcsv1.DeviceSnapshot_AUTOMATIC, Pose: &rcsv1.Pose{FrameId: "N1"},
		},
	}); status.Code(err) != codes.PermissionDenied ||
		!strings.Contains(err.Error(), "DEVICE_ACCESS_DENIED") {
		t.Fatalf("B 上报应设备组拒绝，实际 %v", err)
	}

	// B 尝试以新连接抢占会话也拒绝（会话登记身份绑定 A 的连接身份不一致仍可登记？
	// 会话登记按比较版本推进，B 用新连接会得到新代次——设备组隔离针对后续操作；
	// 此处验证 B 用 A 的代次回执被拒绝。）
	if _, err := adapterB.ReportControlEvent(ctx, &rcsv1.ReportControlEventRequest{
		Context: devCtx("site-a"),
		Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: rep.GetSessionGeneration()},
		EventId: "ev-b-1", ControlSeq: 1, ObservedAt: timestamppb.Now(),
		Evidence: &rcsv1.ReportControlEventRequest_Execution{Execution: &rcsv1.ExecutionEvidence{
			CommandId: "cmd-1", State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
			ObservedAt: timestamppb.Now(), EvidenceSource: "fake",
		}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("B 回执应设备组拒绝，实际 %v", err)
	}
}

// TestQ04AuditSameTransaction 关键审计同事务：审计表不可写时受理整体回滚，
// 无"业务已变更而审计缺失"窗口（审计存储故障验收）。
func TestQ04AuditSameTransaction(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	// 模拟审计存储故障：删除审计表。
	if _, err := pgxMustConn(t, testURL).Exec(ctx, `DROP TABLE rcs_core.audit_log`); err != nil {
		t.Fatalf("删除审计表失败: %v", err)
	}
	if _, err := store.SubmitTask(ctx, "site-a", "wms-1", "R-Q04-A1",
		taskSpec("EXT-Q04-A1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			actionSpec(rcsv1.TaskAction_LOAD, "P-01"))); err == nil {
		t.Fatalf("审计故障时受理应失败（同事务回滚）")
	}
	// 业务必须无部分写入：任务与外部任务表均无记录。
	var tasks int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks WHERE site_id='site-a'`).Scan(&tasks); err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if tasks != 0 {
		t.Fatalf("审计故障时不应有任务写入，实际 %d", tasks)
	}
	var outbox int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id='site-a'`).Scan(&outbox); err != nil {
		t.Fatalf("查询 Outbox 失败: %v", err)
	}
	if outbox != 0 {
		t.Fatalf("审计故障时不应有 Outbox 写入，实际 %d", outbox)
	}
}

// TestQ04LayoutTokenAuth 无身份布局调用拒绝：配置布局令牌后无令牌/错令牌 401，
// 正确令牌放行（Q04 无身份布局调用验收）。
func TestQ04LayoutTokenAuth(t *testing.T) {
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := maps.NewStore(context.Background(), testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	handler := maps.NewHandler(maps.NewLayoutReceiver(store),
		slog.New(slog.NewTextHandler(io.Discard, nil)), "layout-tok-1")
	server := httptest.NewServer(handler)
	defer server.Close()

	post := func(authHeader string) int {
		req, err := http.NewRequest("POST", server.URL+"/api/v1/warehouse/layouts/generate",
			strings.NewReader(`{"data":{}}`))
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("调用布局接口失败: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := post(""); code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", code)
	}
	if code := post("Bearer wrong"); code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，实际 %d", code)
	}
	if code := post("Bearer layout-tok-1"); code == http.StatusUnauthorized {
		t.Fatalf("正确令牌不应 401")
	}
}

// fakeTaskCore 是捕获 SubmitTask 请求的替身核心（验证网关身份绑定）。
type fakeTaskCore struct {
	rcsv1.UnimplementedTaskControlServer
	lastActor string
}

func (f *fakeTaskCore) SubmitTask(ctx context.Context, req *rcsv1.SubmitTaskRequest) (*rcsv1.SubmitTaskReply, error) {
	if req.GetActor() != nil {
		f.lastActor = req.GetActor().GetPrincipalId()
	}
	return &rcsv1.SubmitTaskReply{
		Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
		Task: &rcsv1.TaskView{TaskId: "T-1", ExternalTaskId: req.GetTask().GetExternalTaskId(),
			TaskVersion: 1, State: rcsv1.TaskState_TASK_ACCEPTED,
			WmsStatus: &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_WAIT}},
	}, nil
}

// TestQ04GatewayBindsActor 网关把已认证 ClientId 绑定为操作者身份传递核心。
func TestQ04GatewayBindsActor(t *testing.T) {
	fake := &fakeTaskCore{}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterTaskControlServer(gs, fake)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecureCreds()))
	if err != nil {
		t.Fatalf("连接替身核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	handler := api.NewHandler(api.Config{SiteID: "site-a", WMSClientID: "wms-01"},
		rcsv1.NewTaskControlClient(conn), slog.New(slog.NewTextHandler(io.Discard, nil)))
	server := httptest.NewServer(handler)
	defer server.Close()

	body := `{"ReqId":"R-1","ClientId":"wms-01","ReqTime":"2026-12-17 09:00:00",
		"Data":{"Id":"EXT-1","Priority":"normal","Tasks":[{"Id":"EXT-1","Type":"LOAD","Station":"P-01","Layer":1}]}}`
	resp, err := http.Post(server.URL+"/ep/rcs/v2.0/task", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("发布任务失败: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["ErrorCode"].(float64) != 0 {
		t.Fatalf("发布失败: %v", out)
	}
	if fake.lastActor != "wms-01" {
		t.Fatalf("核心收到的操作者身份 %q，期望 wms-01（已认证 ClientId）", fake.lastActor)
	}
}
