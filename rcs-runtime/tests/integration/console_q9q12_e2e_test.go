package integration

// Q9–Q12 控制台处置端到端验证（真 PostgreSQL + 真实 HTTP 入口 + gRPC 核心 +
// 本地 WMS 回执端 + 回传/导出异步工作者）。
//
// 与 console_test.go 的差异：本文件全部经 rcs-api 的 HTTP 路由发起，核心走
// bufconn 上的真实 gRPC 服务，Q9 由 api.OutboxWorker 真实 POST 到本地 WMS 模拟端，
// Q11 导出由 core.ConsoleWorker 真实生成并从 HTTP 下载；用于验收“改动能端到端工作”，
// 而不仅是方法级调用。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/api"
	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

const consoleE2EPrincipal = "alice"

// consoleE2E 是 Q9–Q12 端到端夹具：一次性真库、真实迁移、gRPC 核心、
// HTTP 入口、控制台异步工作者，以及可选 HA 门禁。
type consoleE2E struct {
	t          *testing.T
	url        string
	conn       *pgx.Conn
	store      *core.Store
	console    rcsv1.ConsoleOpsClient
	ops        rcsv1.OpsStatusClient
	callback   rcsv1.CallbackOutboxClient
	worker     *core.ConsoleWorker
	guard      *core.HAGuard
	httpURL    string
	httpClient *http.Client
	gateDir    string
}

// newConsoleE2E 建一次性库并启动控制台端到端夹具。
func newConsoleE2E(t *testing.T, withHA bool) *consoleE2E {
	t.Helper()
	url := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, url)
	applyRealMigrations(t, conn)
	ctx := context.Background()
	store, err := core.NewStore(ctx, url)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	store.ConfigureEpochPolicy(core.EpochEnforcementObserve, nil)

	var (
		guard   *core.HAGuard
		gateDir string
		svc     *core.Service
	)
	if withHA {
		gateDir = t.TempDir()
		bootID := fmt.Sprintf("boot-e2e-%d", time.Now().UnixNano())
		guard = core.NewHAGuard(store, core.HAConfig{
			Enabled: true, Mode: "active", SiteID: consoleSite, GateDir: gateDir,
			BootID: bootID, NodeID: "node-" + bootID, LeaseTTL: time.Minute,
			Heartbeat: time.Second, Allocator: core.EpochAllocatorCore,
		}, nil)
		svc = core.NewServiceWithHA(store, consoleSite, nil, guard)
		activateConsoleSite(t, store, gateDir, bootID)
	} else {
		svc = core.NewService(store, consoleSite)
	}

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterConsoleOpsServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	grpcConn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = grpcConn.Close() })

	consoleClient := rcsv1.NewConsoleOpsClient(grpcConn)
	opsClient := rcsv1.NewOpsStatusClient(grpcConn)
	handler := api.NewAdminHandlerWithConsole(api.Config{
		SiteID: consoleSite,
		ConsoleTokens: map[string]api.ConsoleCredential{
			"console-ok":      {SiteID: consoleSite, PrincipalID: consoleE2EPrincipal},
			"console-nogrant": {SiteID: consoleSite, PrincipalID: "bob"},
		},
		AdminTokens:       map[string]string{"admin-token": consoleSite},
		PolicyAdminTokens: map[string]string{"policy-token": consoleSite},
		HAGateDir:         gateDir,
	}, nil, opsClient, nil, nil, consoleClient,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &consoleE2E{
		t: t, url: url, conn: conn, store: store,
		console: consoleClient, ops: opsClient,
		callback: rcsv1.NewCallbackOutboxClient(grpcConn),
		worker:   core.NewConsoleWorker(store, consoleSite, nil),
		guard:    guard, httpURL: srv.URL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		gateDir:    gateDir,
	}
}

// doRequest 发起一次 HTTP 请求（不触发 t.Fatal，供并发用例收集结果）。
func (h *consoleE2E) doRequest(method, path, token, requestID string,
	body any) (int, http.Header, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.httpURL+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

// request 发起 HTTP 请求并在传输失败时终止用例。
func (h *consoleE2E) request(method, path, token, requestID string,
	body any) (int, http.Header, []byte) {
	h.t.Helper()
	status, header, raw, err := h.doRequest(method, path, token, requestID, body)
	if err != nil {
		h.t.Fatalf("%s %s 请求失败: %v", method, path, err)
	}
	return status, header, raw
}

// seedGrant 授权控制台身份的动作码。
func (h *consoleE2E) seedGrant(t *testing.T, principal string, actions ...string) {
	t.Helper()
	for i, action := range actions {
		if _, err := h.conn.Exec(context.Background(),
			`INSERT INTO rcs_core.console_grants
			 (grant_id, site_id, principal_id, action, granted_by)
			 VALUES ($1,$2,$3,$4,'e2e')`,
			fmt.Sprintf("grant-e2e-%s-%s-%d", principal, action, i),
			consoleSite, principal, action); err != nil {
			t.Fatalf("授权 %s 失败: %v", action, err)
		}
	}
}

// seedTask 写入任务状态行（可带 WMS 车辆）。
func (h *consoleE2E) seedTask(t *testing.T, taskID string, state int32,
	version int64, wmsVehicle string) {
	t.Helper()
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class,
		  task_version, request_digest, program, wms_vehicle_id)
		 VALUES ($1,$2,'wms','EXT-'||$1,$3,2,$4,'digest','{}'::jsonb,$5)
		 ON CONFLICT (task_id) DO UPDATE
		 SET state=EXCLUDED.state, task_version=EXCLUDED.task_version,
		     wms_vehicle_id=EXCLUDED.wms_vehicle_id`,
		taskID, consoleSite, state, version, wmsVehicle); err != nil {
		t.Fatalf("写任务 %s 失败: %v", taskID, err)
	}
}

// seedDevice 写入车辆、设备会话与新鲜状态快照（Q12 设备项通过）。
func (h *consoleE2E) seedDevice(t *testing.T, deviceID, taskID string, generation int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles
		 (vehicle_id, site_id, current_domain_id, assigned_task_id, updated_at)
		 VALUES ($1,$2,'dom-e2e',$3,now())`,
		deviceID, consoleSite, taskID); err != nil {
		t.Fatalf("写车辆失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_sessions
		 (device_id, site_id, session_generation, connection_id, updated_at)
		 VALUES ($1,$2,$3,'conn-e2e',now())`,
		deviceID, consoleSite, generation); err != nil {
		t.Fatalf("写设备会话失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ($1,$2,$3,1,'{}'::jsonb,now())`,
		deviceID, consoleSite, generation); err != nil {
		t.Fatalf("写设备快照失败: %v", err)
	}
}

// outboxSeed 是直接注入 Outbox 的种子。
type outboxSeed struct {
	eventKey    string
	destination string
	taskID      string
	version     int64
	status      string
	attempt     int32
	manualCount int32
	lastHTTP    *int32
	lastError   string
	payload     []byte
	createdAt   time.Time
}

// seedOutbox 写入一条 Outbox 事件（含人工重投计数与最近投递结果）。
func (h *consoleE2E) seedOutbox(t *testing.T, seed outboxSeed) {
	t.Helper()
	if seed.destination == "" {
		seed.destination = consoleSite
	}
	if seed.createdAt.IsZero() {
		seed.createdAt = time.Now().UTC()
	}
	if _, err := h.conn.Exec(context.Background(),
		`INSERT INTO rcs_core.outbox
		 (site_id, destination_id, event_key, task_id, projection_version, payload,
		  status, delivery_attempt, manual_resend_count, last_http_status,
		  last_error_code, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		consoleSite, seed.destination, seed.eventKey, seed.taskID, seed.version,
		seed.payload, seed.status, seed.attempt, seed.manualCount, seed.lastHTTP,
		seed.lastError, seed.createdAt); err != nil {
		t.Fatalf("写 Outbox 事件 %s 失败: %v", seed.eventKey, err)
	}
}

// startWMSWorker 启动真实回传工作者，向本地 WMS 模拟端投递。
func (h *consoleE2E) startWMSWorker(t *testing.T, statusURL string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	worker := api.NewOutboxWorker(h.callback, api.CallbackConfig{
		SiteID: consoleSite, StatusURL: statusURL, ClientID: "RCS-01",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go worker.Run(ctx)
}

// exportAndDownload 创建导出、异步生成、等待 READY 并下载制品。
func (h *consoleE2E) exportAndDownload(t *testing.T, operationID, kind, tag string,
	filters map[string]any) []byte {
	t.Helper()
	status, _, body := h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", tag+"-create", map[string]any{
			"operationId": operationID, "kind": kind, "format": "JSONL",
			"reason": "未知字段白名单端到端验证", "filters": filters,
		})
	requireHTTP(t, status, http.StatusAccepted, body, tag+" 创建导出")
	exportID, _ := decodeObject(t, body)["exportId"].(string)
	if exportID == "" {
		t.Fatalf("%s 创建导出缺少 exportId: %s", tag, body)
	}
	if _, err := h.worker.RunOnce(context.Background()); err != nil {
		t.Fatalf("%s 生成导出失败: %v", tag, err)
	}
	if !waitFor(t, 10*time.Second, func() bool {
		st, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID,
			"console-ok", tag+"-poll", nil)
		return st == http.StatusOK && decodeObject(t, raw)["state"] == "READY"
	}) {
		t.Fatalf("%s 导出未就绪", tag)
	}
	status, _, artifact := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID+"/download",
		"console-ok", tag+"-download", nil)
	requireHTTP(t, status, http.StatusOK, artifact, tag+" 下载导出")
	return artifact
}

// countAudit 统计符合条件的成功审计条数。
func (h *consoleE2E) countAudit(t *testing.T, action, requestID, objectKey string) int {
	t.Helper()
	query := `SELECT count(*) FROM rcs_core.audit_log
	          WHERE site_id=$1 AND action=$2 AND result='ok'`
	args := []any{consoleSite, action}
	if requestID != "" {
		args = append(args, requestID)
		query += fmt.Sprintf(" AND request_id=$%d", len(args))
	}
	if objectKey != "" {
		args = append(args, objectKey)
		query += fmt.Sprintf(" AND object_key=$%d", len(args))
	}
	var count int
	if err := h.conn.QueryRow(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatalf("查询审计 %s 失败: %v", action, err)
	}
	return count
}

// e2eStatusPayload 构造协议状态回调快照（带 WMS 状态，供真实回传使用）。
func e2eStatusPayload(t *testing.T, eventKey, taskID string, occurredAt time.Time,
	wmsState rcsv1.WmsTaskStatus_State, vehicleID string) []byte {
	t.Helper()
	event := &rcsv1.CallbackEvent{
		EventId: eventKey, SiteId: consoleSite, TaskId: taskID,
		ExternalTaskId: "EXT-" + taskID, TaskVersion: 3,
		OccurredAt: timestamppb.New(occurredAt),
		Payload: &rcsv1.CallbackEvent_StatusChanged{
			StatusChanged: &rcsv1.TaskView{
				TaskId: taskID, ExternalTaskId: "EXT-" + taskID,
				State: rcsv1.TaskState_TASK_READY,
				WmsStatus: &rcsv1.WmsTaskStatus{
					State:               wmsState,
					VehicleId:           proto.String(vehicleID),
					ExternalStationCode: proto.String("P-01"),
				},
			},
		},
	}
	raw, err := protojson.Marshal(event)
	if err != nil {
		t.Fatalf("编码回调事件失败: %v", err)
	}
	return raw
}

// e2eRawEvidencePayload 构造带凭据/载具号/令牌引用的原始回传快照，
// 用于验证证据查询与导出不会泄露凭据、载具号已掩码。
func e2eRawEvidencePayload(t *testing.T, eventKey, taskID string, occurredAt time.Time) []byte {
	t.Helper()
	doc := map[string]any{
		"eventId":        eventKey,
		"siteId":         consoleSite,
		"taskId":         taskID,
		"externalTaskId": "EXT-" + taskID,
		"taskVersion":    3,
		"occurredAt":     occurredAt.Format(time.RFC3339),
		"statusChanged": map[string]any{
			"taskId":            taskID,
			"carrierNo":         "ABCD1234",
			"carrierNos":        []string{"XY9876", "12"},
			"leaseToken":        "lease-secret-123",
			"confirmationToken": "cfm-secret-123",
			"authorization":     "Bearer secret-auth",
			"password":          "p@ss-secret",
			"secret":            "s3cr3t-value",
			"accessToken":       "access-token-value",
			"token":             "plain-token-value",
			"vehicleTokenRef":   "vehicle-token-raw",
			"deviceTokenRef":    "device-token-raw",
			"unknownNested":     "nested-internal-value",
		},
		"internalTop": "top-internal-value",
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("编码证据快照失败: %v", err)
	}
	return raw
}

// decodeObject 解析 JSON 对象响应。
func decodeObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应失败: %v（%s）", err, raw)
	}
	return out
}

// requireHTTP 断言 HTTP 状态并输出响应体。
func requireHTTP(t *testing.T, got, want int, body []byte, step string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: HTTP %d，期望 %d，响应 %s", step, got, want, body)
	}
}

// int32Value 返回 int32 指针。
func int32Value(v int32) *int32 { return &v }

// wmsFractionDigits 返回 ReqTime 小数秒位数（无小数返回 0）。
func wmsFractionDigits(t *testing.T, value any) int {
	t.Helper()
	text, ok := value.(string)
	if !ok {
		t.Fatalf("ReqTime 不是字符串: %v", value)
	}
	dot := strings.IndexByte(text, '.')
	if dot < 0 {
		return 0
	}
	count := 0
	for _, r := range text[dot+1:] {
		if r < '0' || r > '9' {
			break
		}
		count++
	}
	return count
}

// snapshot 返回 WMS 已收请求的快照（并发安全）。
func (f *fakeWMS) snapshot() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.requests))
	copy(out, f.requests)
	return out
}

// TestConsoleQ9ResendEndToEnd 覆盖 Q9 真实重投闭环：
// 种子“超过重试上限”的待处置事件 → HTTP 预览/确认 → 回传工作者 POST 到 WMS →
// WMS 收到原 ReqId/ReqTime/原报文，Outbox 转 DELIVERED，manualResendCount 递增。
func TestConsoleQ9ResendEndToEnd(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "callback.read", "callback.resend")
	h.seedTask(t, "T-RESEND", 5, 1, "")

	// 毫秒以下使用 9 位纳秒，验证预览与实发都截断为最多 7 位小数秒。
	occurred := time.Date(2026, 12, 19, 10, 0, 0, 123456789, time.UTC)
	payload := e2eStatusPayload(t, "evt-resend", "T-RESEND", occurred,
		rcsv1.WmsTaskStatus_WAIT, "V-E2E")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-resend", destination: consoleSite, taskID: "T-RESEND",
		version: 5, status: "review", attempt: 6,
		lastHTTP: int32Value(500), lastError: "HTTP_500",
		payload: payload, createdAt: occurred.Add(-time.Minute),
	})
	var payloadBefore string
	if err := h.conn.QueryRow(ctx,
		`SELECT payload::text FROM rcs_core.outbox WHERE site_id=$1 AND event_key='evt-resend'`,
		consoleSite).Scan(&payloadBefore); err != nil {
		t.Fatalf("读取原报文失败: %v", err)
	}

	wms := newFakeWMS(ackHandler)
	wmsServer := httptest.NewServer(wms)
	t.Cleanup(wmsServer.Close)
	h.startWMSWorker(t, wmsServer.URL+"/external/v2.0/task/status")

	base := "/api/v1/sites/" + consoleSite + "/callback-events/evt-resend"
	status, _, body := h.request(http.MethodPost, base+"/resend-preview",
		"console-ok", "req-q9-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 预览")
	preview := decodeObject(t, body)
	if preview["resendable"] != true {
		t.Fatalf("Q9 预览应可重投: %s", body)
	}
	token, _ := preview["confirmationToken"].(string)
	if token == "" {
		t.Fatalf("Q9 预览应返回一次性确认令牌: %s", body)
	}
	if preview["reqId"] != "evt-resend" {
		t.Fatalf("Q9 预览应复用原 ReqId: %s", body)
	}
	// V2.13 约定：预览 ReqTime 与回传实际投递逐字节一致（UTC、无时区后缀、最多 7 位小数秒）。
	wmsReqTime := occurred.UTC().Format("2006-01-02T15:04:05.9999999")
	if preview["reqTime"] != wmsReqTime {
		t.Fatalf("Q9 预览 ReqTime=%v，期望 %s", preview["reqTime"], wmsReqTime)
	}
	if strings.Contains(fmt.Sprint(preview["reqTime"]), "Z") {
		t.Fatalf("Q9 预览 ReqTime 不应带 Z 后缀: %v", preview["reqTime"])
	}
	if preview["status"] != "NEEDS_REVIEW" {
		t.Fatalf("Q9 预览应展示待处置状态: %s", body)
	}
	// 预览摘要：与原事件一致，摘要为原 payload 文本的 sha256。
	sum := sha256.Sum256([]byte(payloadBefore))
	if preview["payloadDigest"] != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("Q9 预览 payloadDigest=%v，期望原报文摘要", preview["payloadDigest"])
	}
	if preview["destinationId"] != consoleSite || preview["taskId"] != "T-RESEND" ||
		preview["externalTaskId"] != "EXT-T-RESEND" || preview["eventType"] == "" {
		t.Fatalf("Q9 预览摘要字段不符: %s", body)
	}
	if fmt.Sprint(preview["lastHttpStatus"]) != "500" || preview["lastErrorCode"] != "HTTP_500" {
		t.Fatalf("Q9 预览应展示上次投递结果: %s", body)
	}
	// 确认令牌只应在预览响应出现一次，证据查询不得回显。
	status, _, detailBody := h.request(http.MethodGet, base, "console-ok", "req-q9-detail", nil)
	requireHTTP(t, status, http.StatusOK, detailBody, "Q9 事件详情")
	if strings.Contains(string(detailBody), token) {
		t.Fatalf("Q9 确认令牌被事件详情回显: %s", detailBody)
	}
	if fmt.Sprint(preview["deliveryAttempt"]) != "6" {
		t.Fatalf("Q9 预览尝试号不符: %s", body)
	}
	if v, ok := preview["manualResendCount"]; ok && fmt.Sprint(v) != "0" {
		t.Fatalf("Q9 预览人工重投计数应为 0: %s", body)
	}

	// 重复预览：同一主体同一事件 1s 内应被限频。
	status, _, body = h.request(http.MethodPost, base+"/resend-preview",
		"console-ok", "req-q9-preview-dup", map[string]any{"destinationId": consoleSite})
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "BACKPRESSURE") {
		t.Fatalf("Q9 重复预览应 429/BACKPRESSURE，实际 %d %s", status, body)
	}

	status, _, body = h.request(http.MethodPost, base+"/resend",
		"console-ok", "req-q9-resend", map[string]any{
			"operationId":             "op-q9-1",
			"destinationId":           consoleSite,
			"reason":                  "超过重试上限后人工重投",
			"confirmationToken":       token,
			"expectedDeliveryAttempt": 6,
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q9 确认重投")
	resend := decodeObject(t, body)
	if resend["status"] != "PENDING" || resend["disposition"] != "created" {
		t.Fatalf("Q9 重投应 PENDING/created: %s", body)
	}
	if fmt.Sprint(resend["manualResendCount"]) != "1" {
		t.Fatalf("Q9 重投后 manualResendCount 应递增为 1: %s", body)
	}

	if !waitFor(t, 10*time.Second, func() bool {
		var st string
		_ = h.conn.QueryRow(ctx,
			`SELECT status FROM rcs_core.outbox WHERE site_id=$1 AND event_key='evt-resend'`,
			consoleSite).Scan(&st)
		return st == "delivered"
	}) {
		var st string
		var manual int32
		_ = h.conn.QueryRow(ctx,
			`SELECT status, manual_resend_count FROM rcs_core.outbox
			 WHERE site_id=$1 AND event_key='evt-resend'`, consoleSite).Scan(&st, &manual)
		t.Fatalf("Q9 重投后事件未送达: status=%s manualResendCount=%d", st, manual)
	}
	if !waitRequests(t, wms, 1, 5*time.Second) {
		t.Fatalf("Q9 重投后 WMS 未收到回调，已收 %d 次", wms.count())
	}

	reqs := wms.snapshot()
	req := reqs[len(reqs)-1]
	if req["ReqId"] != "evt-resend" {
		t.Fatalf("WMS 收到 ReqId=%v，期望原 ReqId evt-resend", req["ReqId"])
	}
	if req["ReqTime"] != wmsReqTime || req["ReqTime"] != preview["reqTime"] {
		t.Fatalf("WMS 收到 ReqTime=%v，预览 %v，期望逐字节一致 %s",
			req["ReqTime"], preview["reqTime"], wmsReqTime)
	}
	if digits := wmsFractionDigits(t, req["ReqTime"]); digits > 7 {
		t.Fatalf("WMS 收到 ReqTime 小数秒 %d 位，超过 7 位: %v", digits, req["ReqTime"])
	}
	if req["ClientId"] != "RCS-01" {
		t.Fatalf("WMS 收到 ClientId=%v，期望 RCS-01", req["ClientId"])
	}
	data, _ := req["Data"].(map[string]any)
	if data["Id"] != "EXT-T-RESEND" || data["Status"] != "wait" ||
		data["VehicleId"] != "V-E2E" || data["Station"] != "P-01" {
		t.Fatalf("WMS 收到报文与原快照不一致: %+v", data)
	}

	var payloadAfter string
	var statusText string
	var manual, attempt int32
	if err := h.conn.QueryRow(ctx,
		`SELECT payload::text, status, manual_resend_count, delivery_attempt
		 FROM rcs_core.outbox WHERE site_id=$1 AND event_key='evt-resend'`,
		consoleSite).Scan(&payloadAfter, &statusText, &manual, &attempt); err != nil {
		t.Fatalf("读取重投后事件失败: %v", err)
	}
	if payloadAfter != payloadBefore {
		t.Fatalf("Q9 重投不应改写原报文:\nbefore=%s\nafter=%s", payloadBefore, payloadAfter)
	}
	if statusText != "delivered" || manual != 1 || attempt != 7 {
		t.Fatalf("Q9 重投后 Outbox 状态不符: status=%s manual=%d attempt=%d（期望 delivered/1/7）",
			statusText, manual, attempt)
	}
	if n := h.countAudit(t, "callback.resend", "req-q9-resend", "callback:evt-resend"); n == 0 {
		t.Fatalf("Q9 重投缺少成功审计")
	}
}

// TestConsoleQ9ResendEdgeCases 覆盖 Q9 顺序冲突、二次确认令牌过期/复用、
// 异参 operationId 冲突（不启动回传工作者，保持事件状态可控）。
func TestConsoleQ9ResendEdgeCases(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "callback.resend")
	occurred := time.Now().UTC().Truncate(time.Second)

	h.seedTask(t, "T-ORDER", 5, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-order-new", taskID: "T-ORDER", version: 6, status: "delivered",
		payload: e2eStatusPayload(t, "evt-order-new", "T-ORDER", occurred.Add(-time.Minute),
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred.Add(-time.Minute),
	})
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-order-old", taskID: "T-ORDER", version: 5, status: "review",
		payload: e2eStatusPayload(t, "evt-order-old", "T-ORDER", occurred.Add(-2*time.Minute),
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred.Add(-2 * time.Minute),
	})

	// 顺序冲突：预览阻断并指出阻塞事件，确认同样被拒。
	status, _, body := h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-order-old/resend-preview",
		"console-ok", "req-q9-order-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 顺序冲突预览")
	preview := decodeObject(t, body)
	if v, ok := preview["resendable"]; ok && v == true {
		t.Fatalf("Q9 顺序冲突预览不应可重投: %s", body)
	}
	if preview["blockReason"] != "CALLBACK_ORDER_CONFLICT" ||
		preview["blockingEventId"] != "evt-order-new" {
		t.Fatalf("Q9 顺序冲突预览不符: %s", body)
	}
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-order-old/resend",
		"console-ok", "req-q9-order-resend", map[string]any{
			"operationId": "op-q9-order", "destinationId": consoleSite,
			"reason": "顺序冲突确认", "confirmationToken": "cfm-deadbeef",
		})
	if status != http.StatusConflict || !strings.Contains(string(body), "CALLBACK_ORDER_CONFLICT") {
		t.Fatalf("Q9 顺序冲突确认应 409/CALLBACK_ORDER_CONFLICT，实际 %d %s", status, body)
	}

	// 二次确认令牌过期。
	h.seedTask(t, "T-EXPIRED", 5, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-expired", taskID: "T-EXPIRED", version: 1, status: "review",
		payload: e2eStatusPayload(t, "evt-expired", "T-EXPIRED", occurred,
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred,
	})
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-expired/resend-preview",
		"console-ok", "req-q9-expired-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 过期令牌预览")
	expiredToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if expiredToken == "" {
		t.Fatalf("Q9 过期令牌预览未返回令牌: %s", body)
	}
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.console_confirmation_tokens
		 SET expires_at=now()-interval '1 second'
		 WHERE site_id=$1 AND event_id='evt-expired' AND used_at IS NULL`,
		consoleSite); err != nil {
		t.Fatalf("模拟令牌过期失败: %v", err)
	}
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-expired/resend",
		"console-ok", "req-q9-expired-resend", map[string]any{
			"operationId": "op-q9-expired", "destinationId": consoleSite,
			"reason": "过期令牌确认", "confirmationToken": expiredToken,
		})
	if status != http.StatusConflict || !strings.Contains(string(body), "CONFIRMATION_EXPIRED") {
		t.Fatalf("Q9 过期令牌应 409/CONFIRMATION_EXPIRED，实际 %d %s", status, body)
	}

	// 同一确认令牌二次使用（成功后复用）。
	h.seedTask(t, "T-REUSE", 5, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-reuse", taskID: "T-REUSE", version: 1, status: "review",
		payload: e2eStatusPayload(t, "evt-reuse", "T-REUSE", occurred,
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred,
	})
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-reuse/resend-preview",
		"console-ok", "req-q9-reuse-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 令牌复用预览")
	reuseToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if reuseToken == "" {
		t.Fatalf("Q9 令牌复用预览未返回令牌: %s", body)
	}
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-reuse/resend",
		"console-ok", "req-q9-reuse-first", map[string]any{
			"operationId": "op-q9-reuse-1", "destinationId": consoleSite,
			"reason": "首次使用确认令牌", "confirmationToken": reuseToken,
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q9 首次使用令牌")
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-reuse/resend",
		"console-ok", "req-q9-reuse-second", map[string]any{
			"operationId": "op-q9-reuse-2", "destinationId": consoleSite,
			"reason": "二次复用确认令牌", "confirmationToken": reuseToken,
		})
	if status != http.StatusConflict || !strings.Contains(string(body), "CONFIRMATION_STALE") {
		t.Fatalf("Q9 复用令牌应 409/CONFIRMATION_STALE，实际 %d %s", status, body)
	}

	// 尝试号冲突 409 后重新预览：新令牌可完成确认。
	h.seedTask(t, "T-REPREVIEW", 5, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-repreview", taskID: "T-REPREVIEW", version: 1, status: "review",
		payload: e2eStatusPayload(t, "evt-repreview", "T-REPREVIEW", occurred,
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred,
	})
	previewPath := "/api/v1/sites/" + consoleSite + "/callback-events/evt-repreview"
	status, _, body = h.request(http.MethodPost, previewPath+"/resend-preview",
		"console-ok", "req-q9-repreview-first", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 重新预览首次预览")
	firstToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if firstToken == "" {
		t.Fatalf("Q9 重新预览首次预览未返回令牌: %s", body)
	}
	status, _, body = h.request(http.MethodPost, previewPath+"/resend",
		"console-ok", "req-q9-repreview-conflict", map[string]any{
			"operationId": "op-q9-repreview-1", "destinationId": consoleSite,
			"reason": "制造尝试号冲突", "confirmationToken": firstToken,
			"expectedDeliveryAttempt": 99,
		})
	if status != http.StatusConflict || !strings.Contains(string(body), "CALLBACK_RESEND_CONFLICT") {
		t.Fatalf("Q9 尝试号冲突应 409/CALLBACK_RESEND_CONFLICT，实际 %d %s", status, body)
	}
	// 预览限频 1s，退避后重新预览并确认。
	time.Sleep(1100 * time.Millisecond)
	status, _, body = h.request(http.MethodPost, previewPath+"/resend-preview",
		"console-ok", "req-q9-repreview-second", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 409 后重新预览")
	secondToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if secondToken == "" || secondToken == firstToken {
		t.Fatalf("Q9 重新预览应签发新令牌: %s", body)
	}
	status, _, body = h.request(http.MethodPost, previewPath+"/resend",
		"console-ok", "req-q9-repreview-confirm", map[string]any{
			"operationId": "op-q9-repreview-2", "destinationId": consoleSite,
			"reason": "重新预览后确认", "confirmationToken": secondToken,
			"expectedDeliveryAttempt": 0,
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q9 重新预览后确认")

	// 异参 operationId 冲突。
	h.seedTask(t, "T-IDEM", 5, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-idem", taskID: "T-IDEM", version: 1, status: "review",
		payload: e2eStatusPayload(t, "evt-idem", "T-IDEM", occurred,
			rcsv1.WmsTaskStatus_WAIT, "V-1"), createdAt: occurred,
	})
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-idem/resend-preview",
		"console-ok", "req-q9-idem-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "Q9 幂等冲突预览")
	idemToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if idemToken == "" {
		t.Fatalf("Q9 幂等冲突预览未返回令牌: %s", body)
	}
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-idem/resend",
		"console-ok", "req-q9-idem-first", map[string]any{
			"operationId": "op-q9-idem", "destinationId": consoleSite,
			"reason": "首次幂等重投", "confirmationToken": idemToken,
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q9 首次幂等重投")
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-idem/resend",
		"console-ok", "req-q9-idem-conflict", map[string]any{
			"operationId": "op-q9-idem", "destinationId": "wms-other",
			"reason": "异参复用幂等键", "confirmationToken": idemToken,
		})
	if status != http.StatusConflict || !strings.Contains(string(body), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("Q9 异参 operationId 应 409/IDEMPOTENCY_CONFLICT，实际 %d %s", status, body)
	}
}

// TestConsoleQ11EvidenceAndExport 覆盖 Q11 证据不泄露凭据、载具号掩码、
// 导出 ndjson 脱敏、创建/完成/下载三段审计。
func TestConsoleQ11EvidenceAndExport(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "callback.read", "evidence.read", "evidence.export")
	occurred := time.Now().UTC().Truncate(time.Second)
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-evidence", taskID: "T-EVIDENCE", version: 3, status: "delivered",
		attempt: 1, payload: e2eRawEvidencePayload(t, "evt-evidence", "T-EVIDENCE", occurred),
		createdAt: occurred,
	})

	secrets := []string{
		"lease-secret-123", "cfm-secret-123", "Bearer secret-auth", "p@ss-secret",
		"s3cr3t-value", "access-token-value", "plain-token-value",
		"vehicle-token-raw", "device-token-raw", "top-internal-value",
	}

	// 证据详情：凭据字段永不返回、载具号掩码、令牌引用掩码、顶层未知字段丢弃。
	status, _, body := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-evidence",
		"console-ok", "req-q11-detail", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 事件详情")
	detail := decodeObject(t, body)
	payloadJSON, _ := detail["payloadJson"].(string)
	if payloadJSON == "" {
		t.Fatalf("Q11 事件详情缺少脱敏报文: %s", body)
	}
	for _, secret := range secrets {
		if strings.Contains(string(body), secret) {
			t.Fatalf("Q11 证据详情泄露凭据/未知字段 %q: %s", secret, body)
		}
	}
	for _, key := range []string{"leaseToken", "confirmationToken", "authorization",
		"password", "secret", "accessToken", "token", "internalTop"} {
		if strings.Contains(payloadJSON, `"`+key+`"`) {
			t.Fatalf("Q11 脱敏报文仍包含凭据键 %s: %s", key, payloadJSON)
		}
	}
	if !strings.Contains(payloadJSON, `"carrierNo":"AB****34"`) ||
		!strings.Contains(payloadJSON, `"carrierNos":["XY****76","****"]`) {
		t.Fatalf("Q11 载具号未按规则掩码: %s", payloadJSON)
	}
	if !strings.Contains(payloadJSON, `"vehicleTokenRef":"****"`) ||
		!strings.Contains(payloadJSON, `"deviceTokenRef":"****"`) {
		t.Fatalf("Q11 令牌引用未掩码: %s", payloadJSON)
	}
	if strings.Contains(payloadJSON, "nested-internal-value") {
		t.Logf("观察：嵌套未知字段未被丢弃（仅顶层白名单生效）: %s", payloadJSON)
	}

	// 创建导出（CALLBACK/JSONL）。
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", "req-q11-create", map[string]any{
			"operationId": "exp-e2e-1", "kind": "CALLBACK", "format": "JSONL",
			"reason":  "Q11 故障复盘取证",
			"filters": map[string]any{"destinationId": consoleSite},
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q11 创建导出")
	created := decodeObject(t, body)
	exportID, _ := created["exportId"].(string)
	if exportID == "" || created["state"] != "QUEUED" || created["disposition"] != "created" {
		t.Fatalf("Q11 创建导出响应不符: %s", body)
	}

	// 异步生成制品。
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("Q11 导出异步生成失败: %v", err)
	}
	var view map[string]any
	if !waitFor(t, 10*time.Second, func() bool {
		st, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID,
			"console-ok", "req-q11-poll", nil)
		if st != http.StatusOK {
			return false
		}
		view = decodeObject(t, raw)
		return view["state"] == "READY"
	}) {
		t.Fatalf("Q11 导出未就绪: %+v", view)
	}
	if fmt.Sprint(view["rowCount"]) != "1" {
		t.Fatalf("Q11 导出行数应为 1: %+v", view)
	}

	// 下载 ndjson 并复核脱敏与响应头。
	status, header, body := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID+"/download",
		"console-ok", "req-q11-download", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 下载导出")
	if !strings.Contains(header.Get("Content-Type"), "application/x-ndjson") ||
		!strings.Contains(header.Get("Content-Disposition"), ".ndjson") {
		t.Fatalf("Q11 下载响应头不符: %v", header)
	}
	if header.Get("X-Row-Count") != "1" {
		t.Fatalf("Q11 下载行数头=%s，期望 1", header.Get("X-Row-Count"))
	}
	sum := sha256.Sum256(body)
	wantDigest := "sha256:" + hex.EncodeToString(sum[:])
	if header.Get("X-Content-Sha256") != wantDigest {
		t.Fatalf("Q11 下载摘要头=%s，期望 %s", header.Get("X-Content-Sha256"), wantDigest)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 1 {
		t.Fatalf("Q11 导出应为 1 行 ndjson，实际 %d 行: %s", len(lines), body)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("Q11 导出 ndjson 不可解析: %v（%s）", err, lines[0])
	}
	if record["eventId"] != "evt-evidence" {
		t.Fatalf("Q11 导出事件不符: %+v", record)
	}
	payload, _ := record["payload"].(map[string]any)
	statusChanged, _ := payload["statusChanged"].(map[string]any)
	if statusChanged["carrierNo"] != "AB****34" {
		t.Fatalf("Q11 导出载具号未掩码: %+v", statusChanged)
	}
	carrierNos, _ := statusChanged["carrierNos"].([]any)
	if len(carrierNos) != 2 || carrierNos[0] != "XY****76" || carrierNos[1] != "****" {
		t.Fatalf("Q11 导出载具号数组未掩码: %+v", statusChanged["carrierNos"])
	}
	if statusChanged["vehicleTokenRef"] != "****" || statusChanged["deviceTokenRef"] != "****" {
		t.Fatalf("Q11 导出令牌引用未掩码: %+v", statusChanged)
	}
	for _, secret := range secrets {
		if strings.Contains(string(body), secret) {
			t.Fatalf("Q11 导出 ndjson 泄露凭据 %q: %s", secret, body)
		}
	}
	for _, key := range []string{"leaseToken", "confirmationToken", "authorization",
		"password", "secret", "accessToken", "token"} {
		if _, ok := statusChanged[key]; ok {
			t.Fatalf("Q11 导出仍包含凭据键 %s: %+v", key, statusChanged)
		}
	}

	// 三段审计：创建、完成、下载分别落库。
	if n := h.countAudit(t, "evidence.export", "req-q11-create", "export:"+exportID); n == 0 {
		t.Fatalf("Q11 缺少创建审计")
	}
	if n := h.countAudit(t, "evidence.export.completed", "", "export:"+exportID); n == 0 {
		t.Fatalf("Q11 缺少完成审计")
	}
	if n := h.countAudit(t, "evidence.export.download", "req-q11-download", "export:"+exportID); n == 0 {
		t.Fatalf("Q11 缺少下载审计")
	}
}

// TestConsoleQ11ExportRowLimit 覆盖 20 万行边界：超过上限拒绝，恰好上限可受理。
func TestConsoleQ11ExportRowLimit(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "evidence.export")
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers (handover_id, site_id, task_id, outcome, occurred_at)
		 SELECT 'ho-bulk-'||g, $1, NULL, 1, now() FROM generate_series(1,200001) AS g`,
		consoleSite); err != nil {
		t.Fatalf("写入 20 万行交接失败: %v", err)
	}
	status, _, body := h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", "req-q11-bulk-over", map[string]any{
			"operationId": "exp-bulk-over", "kind": "HANDOVER", "format": "JSONL",
			"reason": "超过行数上限验证",
		})
	if status != http.StatusBadRequest || !strings.Contains(string(body), "EXPORT_TOO_LARGE") {
		t.Fatalf("Q11 超过 20 万行应 400/EXPORT_TOO_LARGE，实际 %d %s", status, body)
	}
	if _, err := h.conn.Exec(ctx,
		`DELETE FROM rcs_core.handovers WHERE site_id=$1 AND handover_id='ho-bulk-1'`,
		consoleSite); err != nil {
		t.Fatalf("删除一行失败: %v", err)
	}
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", "req-q11-bulk-edge", map[string]any{
			"operationId": "exp-bulk-edge", "kind": "HANDOVER", "format": "JSONL",
			"reason": "恰好 20 万行边界验证",
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q11 恰好 20 万行导出")
	if decodeObject(t, body)["state"] != "QUEUED" {
		t.Fatalf("Q11 边界导出应受理为 QUEUED: %s", body)
	}
}

// TestConsoleQ11ExportConcurrencyLimit 覆盖导出并发 2 的顺序边界。
func TestConsoleQ11ExportConcurrencyLimit(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "evidence.export")
	create := func(index int) (int, []byte) {
		status, _, body := h.request(http.MethodPost,
			"/api/v1/sites/"+consoleSite+"/evidence-exports",
			"console-ok", fmt.Sprintf("req-q11-conc-%d", index), map[string]any{
				"operationId": fmt.Sprintf("exp-conc-%d", index),
				"kind":        "CALLBACK", "format": "JSONL",
				"reason":  "导出并发上限验证",
				"filters": map[string]any{"destinationId": "wms-concurrency"},
			})
		return status, body
	}
	for i := 1; i <= 2; i++ {
		status, body := create(i)
		requireHTTP(t, status, http.StatusAccepted, body, fmt.Sprintf("Q11 并发槽位 %d", i))
	}
	status, body := create(3)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "BACKPRESSURE") {
		t.Fatalf("Q11 第 3 个并发导出应 429/BACKPRESSURE，实际 %d %s", status, body)
	}
}

// TestConsoleQ11ExportConcurrentBurst 覆盖并发 2 的突发边界：3 个同时创建时
// 受理数不得超过 2（超出即视为并发控制失效）。
func TestConsoleQ11ExportConcurrentBurst(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "evidence.export")
	const burst = 3
	type result struct {
		index  int
		status int
		body   []byte
		err    error
	}
	results := make([]result, burst)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			status, _, body, err := h.doRequest(http.MethodPost,
				"/api/v1/sites/"+consoleSite+"/evidence-exports",
				"console-ok", fmt.Sprintf("req-q11-burst-%d", index), map[string]any{
					"operationId": fmt.Sprintf("exp-burst-%d", index),
					"kind":        "CALLBACK", "format": "JSONL",
					"reason":  "并发突发导出验证",
					"filters": map[string]any{"destinationId": "wms-burst"},
				})
			results[index] = result{index: index, status: status, body: body, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	accepted, rejected := 0, 0
	for _, result := range results {
		if result.err != nil {
			t.Fatalf("并发请求 %d 失败: %v", result.index, result.err)
		}
		switch result.status {
		case http.StatusAccepted:
			accepted++
		case http.StatusTooManyRequests:
			rejected++
			if !strings.Contains(string(result.body), "BACKPRESSURE") {
				t.Fatalf("并发请求 %d 429 原因不符: %s", result.index, result.body)
			}
		default:
			t.Fatalf("并发请求 %d 返回意外状态 %d: %s", result.index, result.status, result.body)
		}
	}
	var active int
	if err := h.conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.evidence_exports
		 WHERE site_id=$1 AND state IN ('QUEUED','RUNNING')`, consoleSite).Scan(&active); err != nil {
		t.Fatalf("查询活跃导出失败: %v", err)
	}
	if accepted != 2 || rejected != 1 || active != 2 {
		t.Fatalf("Q11 并发突发行数不符：受理 %d、拒绝 %d、活跃 %d（期望 2/1/2）",
			accepted, rejected, active)
	}
}

// TestConsoleQ12GateReevaluation 覆盖 Q12 六项门禁全通过返回 SATISFIED 且任务
// 仍为 TASK_PAUSED 不被自动恢复；设备未知返回 STILL_BLOCKED；force/override 被拒。
func TestConsoleQ12GateReevaluation(t *testing.T) {
	h := newConsoleE2E(t, true)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "dispatch.reevaluate", "dispatch.reevaluation.read")
	h.seedTask(t, "T-GATE", 6, 3, "V-GATE")
	h.seedDevice(t, "V-GATE", "T-GATE", 7)
	// 资源持有证据：预约归属本任务且持有车辆与任务车辆一致（RESOURCE_OWNERSHIP）。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, window_start, window_end, state)
		 VALUES ('res-gate-1',$1,'dom-e2e','P-GATE','cg-gate','T-GATE','V-GATE',
		         now() - interval '1 minute', now() + interval '10 minutes', 'RESERVED')`,
		consoleSite); err != nil {
		t.Fatalf("写资源预约失败: %v", err)
	}
	// 前序交接证据：单步 CONFIRMED 交接，满足 HANDOVER_SEQUENCE 的前序确认要求。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id, outcome, occurred_at)
		 VALUES ('hov-gate-1',$1,'T-GATE','s1','L-GATE','P-A','P-GATE',1,now())`,
		consoleSite); err != nil {
		t.Fatalf("写交接证据失败: %v", err)
	}
	var updatedBefore string
	if err := h.conn.QueryRow(ctx,
		`SELECT updated_at::text FROM rcs_core.tasks WHERE site_id=$1 AND task_id='T-GATE'`,
		consoleSite).Scan(&updatedBefore); err != nil {
		t.Fatalf("读取任务更新时间失败: %v", err)
	}

	// 强制字段拒绝：顶层与嵌套对象中的 force / override 都必须返回
	// PAYLOAD_OVERRIDE_FORBIDDEN，不能被静默忽略。
	forbiddenBodies := []struct {
		name string
		body map[string]any
	}{
		{"force-top", map[string]any{
			"operationId": "rve-forbidden-force-top",
			"target":      map[string]any{"type": "TASK", "taskId": "T-GATE"},
			"reason":      "顶层 force 应被拒绝",
			"force":       true,
		}},
		{"override-top", map[string]any{
			"operationId": "rve-forbidden-override-top",
			"target":      map[string]any{"type": "TASK", "taskId": "T-GATE"},
			"reason":      "顶层 override 应被拒绝",
			"override":    true,
		}},
		{"force-nested-target", map[string]any{
			"operationId": "rve-forbidden-force-nested",
			"target": map[string]any{
				"type": "TASK", "taskId": "T-GATE", "force": true,
			},
			"reason": "嵌套 force 应被拒绝",
		}},
		{"override-nested-target", map[string]any{
			"operationId": "rve-forbidden-override-nested",
			"target": map[string]any{
				"type": "TASK", "taskId": "T-GATE", "override": true,
			},
			"reason": "嵌套 override 应被拒绝",
		}},
	}
	for _, tc := range forbiddenBodies {
		status, _, body := h.request(http.MethodPost,
			"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations",
			"console-ok", "req-q12-"+tc.name, tc.body)
		if status != http.StatusBadRequest {
			t.Fatalf("Q12 %s 应 400，实际 %d %s", tc.name, status, body)
		}
		reason, _ := decodeObject(t, body)["reason"].(string)
		if reason != "PAYLOAD_OVERRIDE_FORBIDDEN" {
			t.Fatalf("Q12 %s 应 PAYLOAD_OVERRIDE_FORBIDDEN，实际 %s（%s）", tc.name, reason, body)
		}
	}

	// 八项门禁检查全通过。
	status, _, body := h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations",
		"console-ok", "req-q12-gate-create", map[string]any{
			"operationId":         "rve-gate-1",
			"target":              map[string]any{"type": "TASK", "taskId": "T-GATE"},
			"expectedTaskVersion": "3",
			"reason":              "八项门禁复核验证",
			"evidenceRefs":        []string{"evt-gate-1"},
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q12 受理复核")
	accepted := decodeObject(t, body)
	reevaluationID, _ := accepted["reevaluationId"].(string)
	if reevaluationID == "" || accepted["state"] != "PENDING" || accepted["disposition"] != "created" {
		t.Fatalf("Q12 受理响应不符: %s", body)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("Q12 异步复核失败: %v", err)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations/"+reevaluationID,
		"console-ok", "req-q12-gate-read", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q12 查询复核")
	decided := decodeObject(t, body)
	if decided["state"] != "SATISFIED" {
		t.Fatalf("Q12 八项检查通过应 SATISFIED: %s", body)
	}
	checks, _ := decided["checks"].([]any)
	// 本轮验收新增 RESOURCE_OWNERSHIP / HANDOVER_SEQUENCE，共 8 项。
	if len(checks) != 8 {
		t.Fatalf("Q12 应返回 8 项检查: %s", body)
	}
	wantChecks := map[string]bool{
		"EPOCH_LEASE": false, "TASK_STATE": false, "DEVICE_STATE": false,
		"RESOURCE_EVIDENCE": false, "RESOURCE_OWNERSHIP": false,
		"COMMAND_RESULT": false, "HANDOVER_EVIDENCE": false, "HANDOVER_SEQUENCE": false,
	}
	for _, item := range checks {
		check, _ := item.(map[string]any)
		name, _ := check["check"].(string)
		if _, ok := wantChecks[name]; !ok {
			t.Fatalf("Q12 未知检查项 %s: %s", name, body)
		}
		if check["result"] != "PASS" {
			t.Fatalf("Q12 检查项 %s 未通过: %s", name, body)
		}
		wantChecks[name] = true
	}
	for name, seen := range wantChecks {
		if !seen {
			t.Fatalf("Q12 缺少检查项 %s: %s", name, body)
		}
	}

	// 任务仍为 TASK_PAUSED、版本不变、不被自动恢复，且不产生新的回传事件。
	var state int32
	var version int64
	var updatedAfter string
	if err := h.conn.QueryRow(ctx,
		`SELECT state, task_version, updated_at::text FROM rcs_core.tasks
		 WHERE site_id=$1 AND task_id='T-GATE'`, consoleSite).Scan(&state, &version, &updatedAfter); err != nil {
		t.Fatalf("复核后读取任务失败: %v", err)
	}
	if state != int32(rcsv1.TaskState_TASK_PAUSED) || version != 3 || updatedAfter != updatedBefore {
		t.Fatalf("Q12 SATISFIED 不应改写任务：state=%d version=%d updatedBefore=%s updatedAfter=%s",
			state, version, updatedBefore, updatedAfter)
	}
	var outbox int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id='T-GATE'`,
		consoleSite).Scan(&outbox); err != nil {
		t.Fatalf("查询任务回传事件失败: %v", err)
	}
	if outbox != 0 {
		t.Fatalf("Q12 SATISFIED 不应触发自动派发/回传，实际产生 %d 条事件", outbox)
	}

	// 设备未知：STILL_BLOCKED + DEVICE_SESSION_UNKNOWN + 冷却时间。
	h.seedTask(t, "T-BLOCK", 6, 1, "")
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations",
		"console-ok", "req-q12-block-create", map[string]any{
			"operationId": "rve-block-1",
			"target":      map[string]any{"type": "TASK", "taskId": "T-BLOCK"},
			"reason":      "设备未知复核验证",
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q12 受理设备未知复核")
	blockedID, _ := decodeObject(t, body)["reevaluationId"].(string)
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("Q12 设备未知复核失败: %v", err)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations/"+blockedID,
		"console-ok", "req-q12-block-read", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q12 查询设备未知复核")
	blocked := decodeObject(t, body)
	gate, _ := blocked["gate"].(map[string]any)
	if blocked["state"] != "STILL_BLOCKED" || gate["code"] != "DEVICE_SESSION_UNKNOWN" ||
		blocked["nextEligibleAt"] == nil {
		t.Fatalf("Q12 设备未知应 STILL_BLOCKED/DEVICE_SESSION_UNKNOWN 且带冷却: %s", body)
	}

	// 新增检查项缺证据：不得误判 SATISFIED。
	h.seedTask(t, "T-MISS", 6, 1, "V-MISS")
	h.seedDevice(t, "V-MISS", "T-MISS", 1)
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations",
		"console-ok", "req-q12-miss-create", map[string]any{
			"operationId": "rve-miss-1",
			"target":      map[string]any{"type": "TASK", "taskId": "T-MISS"},
			"reason":      "资源/交接证据缺失复核",
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q12 受理缺证据复核")
	missID, _ := decodeObject(t, body)["reevaluationId"].(string)
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("Q12 缺证据复核失败: %v", err)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations/"+missID,
		"console-ok", "req-q12-miss-read", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q12 查询缺证据复核")
	missed := decodeObject(t, body)
	if missed["state"] != "STILL_BLOCKED" {
		t.Fatalf("Q12 缺资源/交接证据应 STILL_BLOCKED，不得 SATISFIED: %s", body)
	}
	missGate, _ := missed["gate"].(map[string]any)
	if missGate["code"] != "RESOURCE_OWNER_MISSING" {
		t.Fatalf("Q12 缺证据门禁码应为 RESOURCE_OWNER_MISSING: %s", body)
	}
	missChecks, _ := missed["checks"].([]any)
	unknownSeen := map[string]bool{}
	for _, item := range missChecks {
		check, _ := item.(map[string]any)
		name, _ := check["check"].(string)
		if name == "RESOURCE_OWNERSHIP" || name == "HANDOVER_SEQUENCE" {
			if check["result"] != "UNKNOWN" {
				t.Fatalf("Q12 %s 缺证据应为 UNKNOWN: %s", name, body)
			}
			unknownSeen[name] = true
		}
	}
	if !unknownSeen["RESOURCE_OWNERSHIP"] || !unknownSeen["HANDOVER_SEQUENCE"] {
		t.Fatalf("Q12 应返回 RESOURCE_OWNERSHIP/HANDOVER_SEQUENCE 检查项: %s", body)
	}
}

// TestConsolePermissionsAndRequestID 覆盖无 console_grants 403、运维/策略令牌 401，
// 以及错误体 requestId 与响应头一致。
func TestConsolePermissionsAndRequestID(t *testing.T) {
	h := newConsoleE2E(t, false)
	h.seedGrant(t, consoleE2EPrincipal, "callback.read")
	path := "/api/v1/sites/" + consoleSite + "/callback-events"

	// 有授权令牌：200。
	status, _, body := h.request(http.MethodGet, path, "console-ok", "req-perm-ok", nil)
	requireHTTP(t, status, http.StatusOK, body, "权限：有授权令牌")

	// 无 console_grants：403 ACTION_ACCESS_DENIED，requestId 与响应头一致。
	status, header, body := h.request(http.MethodGet, path, "console-nogrant", "req-perm-403", nil)
	requireHTTP(t, status, http.StatusForbidden, body, "权限：无授权令牌")
	denied := decodeObject(t, body)
	if denied["reason"] != "ACTION_ACCESS_DENIED" {
		t.Fatalf("无授权应 ACTION_ACCESS_DENIED: %s", body)
	}
	if denied["requestId"] != "req-perm-403" || header.Get("X-Request-Id") != "req-perm-403" {
		t.Fatalf("403 requestId 与响应头不一致: body=%v header=%s", denied["requestId"],
			header.Get("X-Request-Id"))
	}

	// 运维令牌与策略令牌不登记在控制台令牌集：401。
	for _, tc := range []struct {
		token     string
		requestID string
		label     string
	}{
		{"admin-token", "req-perm-ops", "运维令牌"},
		{"policy-token", "req-perm-policy", "策略令牌"},
		{"unknown-token", "req-perm-unknown", "未登记令牌"},
	} {
		status, header, body := h.request(http.MethodGet, path, tc.token, tc.requestID, nil)
		requireHTTP(t, status, http.StatusUnauthorized, body, "权限："+tc.label)
		payload := decodeObject(t, body)
		if payload["reason"] != "UNAUTHORIZED" {
			t.Fatalf("%s 应 UNAUTHORIZED: %s", tc.label, body)
		}
		if payload["requestId"] != tc.requestID || header.Get("X-Request-Id") != tc.requestID {
			t.Fatalf("%s 401 requestId 与响应头不一致: body=%v header=%s",
				tc.label, payload["requestId"], header.Get("X-Request-Id"))
		}
	}
}

// TestConsoleWritePausedAvailability 覆盖 WRITE_PAUSED：Q9/Q11 可用，Q12 返回 503。
func TestConsoleWritePausedAvailability(t *testing.T) {
	h := newConsoleE2E(t, true)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal, "callback.read", "callback.resend",
		"evidence.read", "evidence.export", "dispatch.reevaluate")
	h.seedTask(t, "T-PAUSE", 6, 1, "")
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-pause", taskID: "T-PAUSE", version: 1, status: "review",
		payload: e2eStatusPayload(t, "evt-pause", "T-PAUSE", time.Now().UTC(),
			rcsv1.WmsTaskStatus_WAIT, "V-PAUSE"), createdAt: time.Now().UTC(),
	})

	lease, found, err := h.store.GetProductionLease(ctx, consoleSite)
	if err != nil || !found {
		t.Fatalf("读取生产租约失败: %v", err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: consoleSite, Mode: ha.ModeWritePaused, ProtectionLevel: ha.ProtectionPaused,
		Reason: "E2E 停写验证", Actor: "test", LeaseToken: lease.LeaseToken,
	}); err != nil {
		t.Fatalf("切换 WRITE_PAUSED 失败: %v", err)
	}

	// Q9：预览与确认均可用。
	base := "/api/v1/sites/" + consoleSite + "/callback-events/evt-pause"
	status, _, body := h.request(http.MethodPost, base+"/resend-preview",
		"console-ok", "req-pause-preview", map[string]any{"destinationId": consoleSite})
	requireHTTP(t, status, http.StatusOK, body, "停写：Q9 预览")
	pauseToken, _ := decodeObject(t, body)["confirmationToken"].(string)
	if pauseToken == "" {
		t.Fatalf("停写期 Q9 预览应返回令牌: %s", body)
	}
	status, _, body = h.request(http.MethodPost, base+"/resend",
		"console-ok", "req-pause-resend", map[string]any{
			"operationId": "op-pause-1", "destinationId": consoleSite,
			"reason": "停写期人工重投", "confirmationToken": pauseToken,
		})
	requireHTTP(t, status, http.StatusAccepted, body, "停写：Q9 确认重投")

	// Q11：查询、创建导出、生成与下载均可用。
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/callback-events",
		"console-ok", "req-pause-list", nil)
	requireHTTP(t, status, http.StatusOK, body, "停写：Q11 查询")
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", "req-pause-export", map[string]any{
			"operationId": "exp-pause-1", "kind": "CALLBACK", "format": "JSONL",
			"reason":  "停写期证据导出",
			"filters": map[string]any{"destinationId": consoleSite},
		})
	requireHTTP(t, status, http.StatusAccepted, body, "停写：Q11 创建导出")
	exportID, _ := decodeObject(t, body)["exportId"].(string)
	if exportID == "" {
		t.Fatalf("停写期创建导出缺少 exportId: %s", body)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("停写期导出生成失败: %v", err)
	}
	if !waitFor(t, 10*time.Second, func() bool {
		st, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID,
			"console-ok", "req-pause-poll", nil)
		return st == http.StatusOK && decodeObject(t, raw)["state"] == "READY"
	}) {
		t.Fatalf("停写期导出未就绪")
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID+"/download",
		"console-ok", "req-pause-download", nil)
	requireHTTP(t, status, http.StatusOK, body, "停写：Q11 下载导出")

	// Q12：返回 503 SITE_NOT_READY，且不落复核记录。
	status, header, body := h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/dispatch-reevaluations",
		"console-ok", "req-pause-reeval", map[string]any{
			"operationId": "rve-pause-1",
			"target":      map[string]any{"type": "TASK", "taskId": "T-PAUSE"},
			"reason":      "停写期不应受理复核",
		})
	requireHTTP(t, status, http.StatusServiceUnavailable, body, "停写：Q12 复核")
	errorBody := decodeObject(t, body)
	if errorBody["reason"] != "SITE_NOT_READY" ||
		errorBody["requestId"] != "req-pause-reeval" ||
		header.Get("X-Request-Id") != "req-pause-reeval" {
		t.Fatalf("停写期 Q12 错误体不符: %s header=%s", body, header.Get("X-Request-Id"))
	}
	for _, leak := range []string{"dial tcp", "transport:"} {
		if strings.Contains(string(body), leak) {
			t.Fatalf("Q12 503 响应泄露内部错误 %q: %s", leak, body)
		}
	}
	if regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}:\d+\b`).Match(body) {
		t.Fatalf("Q12 503 响应泄露 IP:端口: %s", body)
	}
	var count int
	if err := h.conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.dispatch_reevaluations WHERE site_id=$1`,
		consoleSite).Scan(&count); err != nil {
		t.Fatalf("查询复核记录失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("停写期 Q12 不应落复核记录，实际 %d 条", count)
	}
}

// TestConsoleQ11UnknownFieldsDroppedEndToEnd 覆盖 F3：回传事件与命令证据中的
// unknownTop/unknownNested/deepUnknown/unknownArray 在详情、CALLBACK 导出、
// COMMAND 导出中都必须消失，同时契约字段与载具号/令牌引用掩码保留。
func TestConsoleQ11UnknownFieldsDroppedEndToEnd(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal,
		"callback.read", "evidence.read", "evidence.export")
	occurred := time.Now().UTC().Truncate(time.Second)

	payload, err := json.Marshal(map[string]any{
		"eventId": "evt-f3", "siteId": consoleSite, "taskId": "T-F3",
		"externalTaskId": "EXT-T-F3", "taskVersion": 3,
		"occurredAt": occurred.Format(time.RFC3339),
		"statusChanged": map[string]any{
			"taskId": "T-F3", "externalTaskId": "EXT-T-F3", "state": "TASK_READY",
			"reason": map[string]any{
				"code": "OK", "message": "ok",
				"deepUnknown": map[string]any{"b": "deep-value"},
			},
			"blockedByTaskIds": []any{"T-2", map[string]any{"unknownArray": true}},
			"carrierNo":        "ABCD1234",
			"carrierNos":       []any{"XY9876"},
			"vehicleTokenRef":  "vehicle-raw-value",
			"deviceTokenRef":   "device-raw-value",
			"unknownNested":    map[string]any{"inner": "nested-value"},
			"unknownArray":     []any{map[string]any{"inner": "array-value"}},
		},
		"unknownTop":   map[string]any{"inner": "top-value"},
		"unknownArray": []any{"array-top-value"},
		"deepUnknown":  map[string]any{"a": map[string]any{"b": "deep-top-value"}},
	})
	if err != nil {
		t.Fatalf("编码 F3 回传快照失败: %v", err)
	}
	h.seedOutbox(t, outboxSeed{
		eventKey: "evt-f3", taskID: "T-F3", version: 3, status: "delivered",
		attempt: 1, payload: payload, createdAt: occurred,
	})

	forbidden := []string{
		"unknownTop", "unknownNested", "deepUnknown", "unknownArray",
		"nestedUnknown", "top-value", "nested-value", "array-value",
		"array-top-value", "deep-top-value", "deep-value",
		"vehicle-raw-value", "device-raw-value",
	}
	required := []string{
		`"eventId":"evt-f3"`, `"taskId":"T-F3"`, `"externalTaskId":"EXT-T-F3"`,
		`"taskVersion":3`, `"state":"TASK_READY"`, `"code":"OK"`, `"message":"ok"`,
		`"blockedByTaskIds":["T-2"]`, `"carrierNo":"AB****34"`,
		`"carrierNos":["XY****76"]`, `"vehicleTokenRef":"****"`,
		`"deviceTokenRef":"****"`,
	}
	assertPayload := func(scene, text string) {
		t.Helper()
		for _, key := range forbidden {
			if strings.Contains(text, key) {
				t.Fatalf("%s 不应出现未知字段/原值 %q: %s", scene, key, text)
			}
		}
		for _, want := range required {
			if !strings.Contains(text, want) {
				t.Fatalf("%s 应保留契约字段 %q: %s", scene, want, text)
			}
		}
	}

	// 1) 事件详情。
	status, _, body := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/callback-events/evt-f3",
		"console-ok", "req-f3-detail", nil)
	requireHTTP(t, status, http.StatusOK, body, "F3 事件详情")
	detail := decodeObject(t, body)
	payloadJSON, _ := detail["payloadJson"].(string)
	assertPayload("F3 事件详情", payloadJSON)

	// 2) CALLBACK 导出。
	callbackNDJSON := string(h.exportAndDownload(t, "exp-f3-callback", "CALLBACK", "req-f3-callback", nil))
	assertPayload("F3 CALLBACK 导出", callbackNDJSON)

	// 3) 命令证据：protocol_ref 同时塞入四种未知字段，详情不得带出。
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at)
		 VALUES ('att-f3',$1,'dev-f3',1,'cmd-f3',1,'T-F3','S-1',$2,'committed',now())`,
		consoleSite, []byte(`{"orderId":"O-F3","orderUpdateId":2,"actionId":"A-F3",
		 "unknownTop":{"inner":"cmd-top-value"},
		 "unknownNested":{"inner":"cmd-nested-value"},
		 "deepUnknown":{"a":{"b":"cmd-deep-value"}},
		 "unknownArray":[{"inner":"cmd-array-value"}]}`)); err != nil {
		t.Fatalf("写 F3 命令证据失败: %v", err)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence/commands?deviceId=dev-f3",
		"console-ok", "req-f3-command-detail", nil)
	requireHTTP(t, status, http.StatusOK, body, "F3 命令证据详情")
	commandDetail := string(body)
	for _, key := range []string{"unknownTop", "unknownNested", "deepUnknown", "unknownArray",
		"cmd-top-value", "cmd-nested-value", "cmd-deep-value", "cmd-array-value"} {
		if strings.Contains(commandDetail, key) {
			t.Fatalf("F3 命令证据详情不应出现未知字段/原值 %q: %s", key, commandDetail)
		}
	}
	for _, want := range []string{`"commandId":"cmd-f3"`, `"orderId":"O-F3"`,
		`"orderUpdateId":2`, `"actionId":"A-F3"`} {
		if !strings.Contains(commandDetail, want) {
			t.Fatalf("F3 命令证据详情应保留契约字段 %q: %s", want, commandDetail)
		}
	}

	// 4) COMMAND 导出。
	commandNDJSON := string(h.exportAndDownload(t, "exp-f3-command", "COMMAND", "req-f3-command",
		map[string]any{"deviceId": "dev-f3"}))
	for _, key := range []string{"unknownTop", "unknownNested", "deepUnknown", "unknownArray",
		"cmd-top-value", "cmd-nested-value", "cmd-deep-value", "cmd-array-value"} {
		if strings.Contains(commandNDJSON, key) {
			t.Fatalf("F3 COMMAND 导出不应出现未知字段/原值 %q: %s", key, commandNDJSON)
		}
	}
	for _, want := range []string{`"commandId":"cmd-f3"`, `"orderId":"O-F3"`,
		`"orderUpdateId":2`, `"actionId":"A-F3"`} {
		if !strings.Contains(commandNDJSON, want) {
			t.Fatalf("F3 COMMAND 导出应保留契约字段 %q: %s", want, commandNDJSON)
		}
	}
}

// TestConsoleQ11EvidenceFieldsPaginationAndDigest 覆盖本轮 Q11 验收补齐：
// 交接证据 confirmedLoadPointId/carrierNosMasked、动态 maskedFields、
// 游标分页 pageSize/hasMore，以及下载摘要不一致的 ARTIFACT_DIGEST_MISMATCH。
func TestConsoleQ11EvidenceFieldsPaginationAndDigest(t *testing.T) {
	h := newConsoleE2E(t, false)
	ctx := context.Background()
	h.seedGrant(t, consoleE2EPrincipal,
		"callback.read", "evidence.read", "evidence.export")
	occurred := time.Now().UTC().Truncate(time.Second)

	// 交接证据：任务 program 带载具号，outcome=CONFIRMED 时确认点为 to_point_id。
	h.seedTask(t, "T-HO", 6, 1, "V-HO")
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET program='{"carrierNos":["ABCD1234","XY9876"]}'::jsonb
		 WHERE site_id=$1 AND task_id='T-HO'`, consoleSite); err != nil {
		t.Fatalf("写任务载具号失败: %v", err)
	}
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
		  outcome, occurred_at)
		 VALUES ('hov-fields-1',$1,'T-HO','s1','L-HO','P-A','P-B',1,now())`,
		consoleSite); err != nil {
		t.Fatalf("写交接证据失败: %v", err)
	}
	h.seedTask(t, "T-HO-EMPTY", 6, 1, "V-EMPTY")
	if _, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
		  outcome, occurred_at)
		 VALUES ('hov-fields-2',$1,'T-HO-EMPTY','s1','L-EMPTY','P-C','P-D',1,now())`,
		consoleSite); err != nil {
		t.Fatalf("写无载具交接证据失败: %v", err)
	}

	status, _, body := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence/handovers/hov-fields-1",
		"console-ok", "req-q11-ho-detail", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 交接详情")
	handover := decodeObject(t, body)
	if handover["confirmedLoadPointId"] != "P-B" {
		t.Fatalf("Q11 confirmedLoadPointId 应为 P-B: %s", body)
	}
	carriers, _ := handover["carrierNosMasked"].([]any)
	if len(carriers) != 2 || carriers[0] != "AB****34" || carriers[1] != "XY****76" {
		t.Fatalf("Q11 carrierNosMasked 真实掩码值不符: %s", body)
	}

	// maskedFields 动态：有载具号才标记，无载具号不标记。
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence/handovers?taskId=T-HO",
		"console-ok", "req-q11-ho-list", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 有载具交接列表")
	withCarrier := decodeObject(t, body)
	fields, _ := withCarrier["maskedFields"].([]any)
	if !containsAny(fields, "carrierNos") {
		t.Fatalf("Q11 有载具号时 maskedFields 应含 carrierNos: %s", body)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence/handovers?taskId=T-HO-EMPTY",
		"console-ok", "req-q11-ho-empty", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 无载具交接列表")
	emptyList := decodeObject(t, body)
	emptyFields, _ := emptyList["maskedFields"].([]any)
	if containsAny(emptyFields, "carrierNos") {
		t.Fatalf("Q11 无载具号时 maskedFields 不应含 carrierNos: %s", body)
	}
	emptyItems, _ := emptyList["items"].([]any)
	if len(emptyItems) != 1 {
		t.Fatalf("Q11 无载具交接列表条数不符: %s", body)
	}
	if item, _ := emptyItems[0].(map[string]any); len(itemCarrierNos(item)) != 0 {
		t.Fatalf("Q11 无载具交接不应返回 carrierNosMasked: %s", body)
	}

	// 游标分页：3 条事件按 pageSize=2 分两页。
	for i := 1; i <= 3; i++ {
		eventKey := fmt.Sprintf("evt-page-%d", i)
		taskID := fmt.Sprintf("T-PAGE-%d", i)
		h.seedOutbox(t, outboxSeed{
			eventKey: eventKey, taskID: taskID, version: 1, status: "delivered",
			payload: []byte(fmt.Sprintf(
				`{"eventId":%q,"siteId":%q,"taskId":%q,"occurredAt":%q}`,
				eventKey, consoleSite, taskID, occurred.Format(time.RFC3339))),
			createdAt: occurred.Add(-time.Duration(i) * time.Second),
		})
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/callback-events?pageSize=2",
		"console-ok", "req-q11-page-1", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 分页第一页")
	firstPage := decodeObject(t, body)
	if fmt.Sprint(firstPage["pageSize"]) != "2" || firstPage["hasMore"] != true {
		t.Fatalf("Q11 第一页 pageSize/hasMore 不符: %s", body)
	}
	firstItems, _ := firstPage["items"].([]any)
	if len(firstItems) != 2 {
		t.Fatalf("Q11 第一页应有 2 条: %s", body)
	}
	nextToken, _ := firstPage["nextPageToken"].(string)
	if nextToken == "" {
		t.Fatalf("Q11 第一页应返回 nextPageToken: %s", body)
	}
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/callback-events?pageSize=2&pageToken="+url.QueryEscape(nextToken),
		"console-ok", "req-q11-page-2", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 分页第二页")
	secondPage := decodeObject(t, body)
	if fmt.Sprint(secondPage["pageSize"]) != "2" || secondPage["hasMore"] == true {
		t.Fatalf("Q11 第二页 pageSize/hasMore 不符: %s", body)
	}
	secondItems, _ := secondPage["items"].([]any)
	if len(secondItems) != 1 {
		t.Fatalf("Q11 第二页应有 1 条: %s", body)
	}

	// 下载摘要不一致：篡改 sha256 后必须拒绝下发。
	status, _, body = h.request(http.MethodPost,
		"/api/v1/sites/"+consoleSite+"/evidence-exports",
		"console-ok", "req-q11-digest-create", map[string]any{
			"operationId": "exp-digest-1", "kind": "CALLBACK", "format": "JSONL",
			"reason": "摘要不一致验证",
		})
	requireHTTP(t, status, http.StatusAccepted, body, "Q11 摘要导出创建")
	exportID, _ := decodeObject(t, body)["exportId"].(string)
	if exportID == "" {
		t.Fatalf("Q11 摘要导出缺少 exportId: %s", body)
	}
	if _, err := h.worker.RunOnce(ctx); err != nil {
		t.Fatalf("Q11 摘要导出生成失败: %v", err)
	}
	if !waitFor(t, 10*time.Second, func() bool {
		st, _, raw := h.request(http.MethodGet,
			"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID,
			"console-ok", "req-q11-digest-poll", nil)
		return st == http.StatusOK && decodeObject(t, raw)["state"] == "READY"
	}) {
		t.Fatalf("Q11 摘要导出未就绪")
	}
	// 正常制品必须先成功下载，避免把其他错误误判为摘要校验。
	status, _, body = h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID+"/download",
		"console-ok", "req-q11-digest-ok", nil)
	requireHTTP(t, status, http.StatusOK, body, "Q11 正常制品下载")
	if len(body) == 0 {
		t.Fatalf("Q11 正常制品下载不应为空响应")
	}
	if _, err := h.conn.Exec(ctx,
		`UPDATE rcs_core.evidence_exports SET sha256='sha256:'||repeat('0',64)
		 WHERE site_id=$1 AND export_id=$2`, consoleSite, exportID); err != nil {
		t.Fatalf("篡改制品摘要失败: %v", err)
	}
	// 核心 RPC：摘要不一致必须返回 Internal/ARTIFACT_DIGEST_MISMATCH。
	badStream, err := h.console.DownloadEvidenceExport(ctx, &rcsv1.DownloadEvidenceExportRequest{
		Context: consoleContext(1), Actor: consoleActor(consoleE2EPrincipal), ExportId: exportID,
	})
	if err == nil {
		_, err = badStream.Recv()
	}
	if grpcstatus.Code(err) != codes.Internal ||
		!strings.Contains(err.Error(), "ARTIFACT_DIGEST_MISMATCH") {
		t.Fatalf("Q11 摘要不一致核心应 Internal/ARTIFACT_DIGEST_MISMATCH，实际 %v", err)
	}
	// HTTP 层：必须在写响应头前拒绝，返回 500 错误信封，而不是 200 空响应。
	statusCode, header, body := h.request(http.MethodGet,
		"/api/v1/sites/"+consoleSite+"/evidence-exports/"+exportID+"/download",
		"console-ok", "req-q11-digest-download", nil)
	if statusCode != http.StatusInternalServerError {
		t.Fatalf("Q11 摘要不一致 HTTP 应 500，实际 %d（body=%q）", statusCode, body)
	}
	errorBody := decodeObject(t, body)
	requestID, _ := errorBody["requestId"].(string)
	if errorBody["reason"] != "ARTIFACT_DIGEST_MISMATCH" || requestID == "" ||
		requestID != header.Get("X-Request-Id") {
		t.Fatalf("Q11 摘要不一致错误信封不符: %s header=%s", body, header.Get("X-Request-Id"))
	}
	if !strings.Contains(fmt.Sprint(errorBody["msg"]), "导出制品校验失败") {
		t.Fatalf("Q11 摘要不一致错误说明应对用户可读: %s", body)
	}
}

// containsAny 判断字符串值是否出现在 JSON 数组元素中。
func containsAny(values []any, target string) bool {
	for _, value := range values {
		if text, ok := value.(string); ok && text == target {
			return true
		}
	}
	return false
}

// itemCarrierNos 读取交接条目中的载具号数组。
func itemCarrierNos(item map[string]any) []any {
	carriers, _ := item["carrierNosMasked"].([]any)
	return carriers
}
