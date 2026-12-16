package lua

// Lua 运行器单测（无需数据库）：加载与缓存、ABI/摘要校验、沙箱求值、
// 预算超时、意图提取、越权拒绝与输出规模控制。

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// testSource 生成源码及其 SHA-256 摘要。
func testSource(t *testing.T, src string) ([]byte, []byte) {
	t.Helper()
	b := []byte(src)
	sum := sha256.Sum256(b)
	return b, sum[:]
}

// ref 构造 WorkflowRef（源码摘要必须由 testSource 返回）。
func ref(workflowID, revision string, sum []byte) *rcsv1.WorkflowRef {
	return &rcsv1.WorkflowRef{
		WorkflowId:       workflowID,
		WorkflowRevision: revision,
		RuntimeAbi:       ABI,
		SourceSha256:     sum,
	}
}

// loadOK 加载脚本成功。
func loadOK(t *testing.T, rt *Runtime, workflowID, revision string, src string) *rcsv1.WorkflowRef {
	t.Helper()
	b, sum := testSource(t, src)
	r, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow:      ref(workflowID, revision, sum),
		LuaSourceUtf8: b,
	})
	if err != nil {
		t.Fatalf("LoadWorkflow(%s) 失败: %v", workflowID, err)
	}
	return r.GetWorkflow()
}

func TestLoadWorkflowValidateAndCache(t *testing.T) {
	rt := NewRuntime(Options{})
	src := `rcs.step("pickup", "conveyor.request_transfer", {})`
	b, sum := testSource(t, src)

	// 正常加载。
	reply, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: ref("wf-1", "r1", sum), LuaSourceUtf8: b,
	})
	if err != nil {
		t.Fatalf("首次加载失败: %v", err)
	}
	if reply.GetWorkflow().GetWorkflowId() != "wf-1" {
		t.Errorf("加载回显错误: %+v", reply)
	}

	// 坏摘要：字节篡改后摘要不匹配，拒绝加载。
	bad := []byte(src + "\n-- tampered")
	if _, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: ref("wf-1", "r1", sum), LuaSourceUtf8: bad,
	}); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(status.Convert(err).Message(), "WORKFLOW_DIGEST_MISMATCH") {
		t.Errorf("坏摘要应拒绝，got %v", err)
	}

	// ABI 不匹配：拒绝加载。
	abiRef := &rcsv1.WorkflowRef{WorkflowId: "wf-2", WorkflowRevision: "r1",
		RuntimeAbi: "other.abi", SourceSha256: sum}
	if _, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: abiRef, LuaSourceUtf8: b,
	}); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(status.Convert(err).Message(), "WORKFLOW_ABI_MISMATCH") {
		t.Errorf("ABI 不匹配应拒绝，got %v", err)
	}

	// 同版本重放同摘要：复用缓存。
	reply2, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: ref("wf-1", "r1", sum), LuaSourceUtf8: b,
	})
	if err != nil || reply2.GetWorkflow().GetWorkflowId() != "wf-1" {
		t.Errorf("同版本重放应复用缓存: %v %+v", err, reply2)
	}

	// 同版本不同内容（同 ID/版本但源码变了，摘要仍匹配篡改源码）：
	// 使用同 wf-1/r1 但新内容摘要 → 与缓存内容不一致 → 拒绝。
	b2, sum2 := testSource(t, `rcs.step("deliver", "conveyor.request_transfer", {})`)
	if _, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: ref("wf-1", "r1", sum2), LuaSourceUtf8: b2,
	}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("同版本异内容应冲突，got %v", err)
	}

	// 空源码与缺失键拒绝。
	if _, err := rt.LoadWorkflow(&rcsv1.LoadWorkflowRequest{
		Workflow: &rcsv1.WorkflowRef{WorkflowId: "wf-3", WorkflowRevision: "r1", RuntimeAbi: ABI},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("空源码应拒绝，got %v", err)
	}
}

// evalReq 构造求值请求。
func evalReq(workflow *rcsv1.WorkflowRef, checkpoint map[string]any, budget uint32, evID string) *rcsv1.EvaluateNextStepRequest {
	return &rcsv1.EvaluateNextStepRequest{
		Context:           &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"},
		Workflow:          workflow,
		TaskId:            "task-1",
		TaskVersion:       1,
		CheckpointVersion: 0,
		EvaluationId:      evID,
		Inputs:            &structpb.Struct{},
		Checkpoint:        mustStruct(checkpoint),
		BudgetMs:          budget,
	}
}

func mustStruct(m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err != nil {
		panic(err)
	}
	return s
}

func TestEvaluateStepIntentAndCheckpoint(t *testing.T) {
	rt := NewRuntime(Options{})
	src := `
local cp = rcs.checkpoint
if not cp.pickupDone then
  rcs.step("pickup", "conveyor.request_transfer", {
    handoverId = "H0", loadId = "L1", stationPointId = "P-01", direction = "LOAD",
    targetResourceId = "res-1"
  })
  cp.pickupDone = true
else
  rcs.step("deliver", "conveyor.request_transfer", { handoverId = "H1", stationPointId = "P-02" })
end
`
	wf := loadOK(t, rt, "wf-pick", "r1", src)

	reply, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev-1"))
	if err != nil {
		t.Fatalf("求值失败: %v", err)
	}
	action := reply.GetAction()
	if action == nil || action.GetActionType() != "conveyor.request_transfer" {
		t.Fatalf("意图类型错误: %+v", reply.GetIntent())
	}
	if reply.GetStep().GetKey() != "pickup" {
		t.Errorf("步骤键 %s，期望 pickup", reply.GetStep().GetKey())
	}
	if reply.GetEvaluationId() != "ev-1" ||
		reply.GetExpectedTaskVersion() != 1 || reply.GetExpectedCheckpointVersion() != 0 {
		t.Errorf("稳定标识回显错误: %+v", reply)
	}
	params := action.GetParameters().GetFields()
	if params["handoverId"].GetStringValue() != "H0" || params["direction"].GetStringValue() != "LOAD" {
		t.Errorf("参数转换错误: %v", params)
	}
	if action.GetTargetResourceId() != "res-1" {
		t.Errorf("目标资源 %q，期望 res-1", action.GetTargetResourceId())
	}
	// 下一检查点合并脚本改写。
	if reply.GetNextCheckpoint().GetFields()["pickupDone"].GetBoolValue() != true {
		t.Errorf("检查点未携带 pickupDone 改写: %v", reply.GetNextCheckpoint())
	}

	// 恢复重放：同输入同种子再次求值，检查点已含 pickupDone → deliver 分支。
	reply2, err := rt.Evaluate(context.Background(), evalReq(wf,
		map[string]any{"pickupDone": true}, 1000, "ev-2"))
	if err != nil {
		t.Fatalf("二次求值失败: %v", err)
	}
	if reply2.GetStep().GetKey() != "deliver" {
		t.Errorf("检查点驱动分支失败，步骤 %s", reply2.GetStep().GetKey())
	}
}

func TestEvaluateIntents(t *testing.T) {
	rt := NewRuntime(Options{})
	cases := []struct {
		name  string
		src   string
		check func(t *testing.T, reply *rcsv1.EvaluateNextStepReply)
	}{
		{"reserve", `
local cp = rcs.checkpoint
rcs.reserve({"charger-1", "lift-1"}, "2026-12-17T00:00:00Z")
cp.reserved = true
`, func(t *testing.T, r *rcsv1.EvaluateNextStepReply) {
			rv := r.GetReserve()
			if rv == nil || len(rv.GetResourceIds()) != 2 || rv.GetResourceIds()[1] != "lift-1" {
				t.Errorf("reserve 意图错误: %+v", rv)
			}
			if rv.GetWaitUntil() == nil || rv.GetWaitUntil().AsTime().Year() != 2026 {
				t.Errorf("waitUntil 解析错误: %+v", rv.GetWaitUntil())
			}
		}},
		{"wait", `
rcs.wait("gate_handshake", "gate-1", "2026-12-17T08:30:00+08:00")
`, func(t *testing.T, r *rcsv1.EvaluateNextStepReply) {
			w := r.GetWait()
			if w == nil || w.GetEventType() != "gate_handshake" || w.GetSubjectId() != "gate-1" {
				t.Errorf("wait 意图错误: %+v", w)
			}
		}},
		{"complete", `
rcs.complete(true, "OK", "done")
`, func(t *testing.T, r *rcsv1.EvaluateNextStepReply) {
			c := r.GetComplete()
			if c == nil || !c.GetSucceeded() || c.GetReason().GetCode() != "OK" {
				t.Errorf("complete 意图错误: %+v", c)
			}
		}},
		{"compensate", `
rcs.compensate("pickup", "conveyor.request_transfer", { handoverId = "H0", direction = "UNLOAD" })
`, func(t *testing.T, r *rcsv1.EvaluateNextStepReply) {
			a := r.GetAction()
			if a == nil || a.GetCompensatesStepId() != "pickup" {
				t.Errorf("compensate 意图错误: %+v", a)
			}
			if r.GetStep().GetKey() != "compensate.pickup" {
				t.Errorf("补偿步骤键 %s", r.GetStep().GetKey())
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wf := loadOK(t, rt, "wf-"+c.name, "r1", c.src)
			reply, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev-"+c.name))
			if err != nil {
				t.Fatalf("求值失败: %v", err)
			}
			c.check(t, reply)
		})
	}
}

func TestEvaluateErrors(t *testing.T) {
	t.Run("未加载拒绝", func(t *testing.T) {
		rt := NewRuntime(Options{})
		sum := sha256.Sum256([]byte("x"))
		_, err := rt.Evaluate(context.Background(), evalReq(ref("nope", "r1", sum[:]), nil, 1000, "ev"))
		if status.Code(err) != codes.NotFound ||
			!strings.Contains(status.Convert(err).Message(), "WORKFLOW_NOT_LOADED") {
			t.Errorf("未加载应返回 WORKFLOW_NOT_LOADED, got %v", err)
		}
	})
	t.Run("无意图", func(t *testing.T) {
		rt := NewRuntime(Options{})
		wf := loadOK(t, rt, "wf-no-intent", "r1", `local cp = rcs.checkpoint`)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev"))
		if status.Code(err) != codes.InvalidArgument ||
			!strings.Contains(status.Convert(err).Message(), "SCRIPT_NO_INTENT") {
			t.Errorf("无意图应拒绝, got %v", err)
		}
	})
	t.Run("多意图", func(t *testing.T) {
		rt := NewRuntime(Options{})
		wf := loadOK(t, rt, "wf-multi", "r1",
			`rcs.step("a", "x", {}); rcs.step("b", "y", {})`)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev"))
		if status.Code(err) != codes.InvalidArgument ||
			!strings.Contains(status.Convert(err).Message(), "SCRIPT_MULTIPLE_INTENTS") {
			t.Errorf("多意图应拒绝, got %v", err)
		}
	})
	t.Run("脚本阻塞超预算", func(t *testing.T) {
		rt := NewRuntime(Options{MaxBudgetMs: 2000})
		wf := loadOK(t, rt, "wf-hang", "r1", `local i = 0; while true do i = i + 1 end`)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 50, "ev"))
		if status.Code(err) != codes.DeadlineExceeded ||
			!strings.Contains(status.Convert(err).Message(), "EVALUATION_TIMEOUT") {
			t.Errorf("脚本阻塞应超预算, got %v", err)
		}
	})
	t.Run("脚本运行错误", func(t *testing.T) {
		rt := NewRuntime(Options{})
		wf := loadOK(t, rt, "wf-runtime-err", "r1", `error("boom")`)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev"))
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("运行错误应拒绝, got %v", err)
		}
	})
	t.Run("输出规模超限", func(t *testing.T) {
		rt := NewRuntime(Options{MaxOutput: 128})
		src := `
local cp = rcs.checkpoint
cp.blob = string.rep("x", 512)
rcs.step("big", "action", {})
`
		wf := loadOK(t, rt, "wf-big", "r1", src)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev"))
		if status.Code(err) != codes.InvalidArgument ||
			!strings.Contains(status.Convert(err).Message(), "输出上限") {
			t.Errorf("超大检查点应拒绝, got %v", err)
		}
	})
}

// TestServiceCallerIsolation 越权调用拒绝：运行器只允许白名单站点调用。
func TestServiceCallerIsolation(t *testing.T) {
	rt := NewRuntime(Options{})
	svc := NewService(rt, []string{"site-a"})
	src := `rcs.step("pickup", "conveyor.request_transfer", {})`
	b, sum := testSource(t, src)
	wf := ref("wf-1", "r1", sum)

	// 允许站点：正常。
	if _, err := svc.LoadWorkflow(context.Background(), &rcsv1.LoadWorkflowRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a"}, Workflow: wf, LuaSourceUtf8: b,
	}); err != nil {
		t.Fatalf("允许站点被拒: %v", err)
	}
	// 越权站点：拒绝且无业务写入。
	if _, err := svc.LoadWorkflow(context.Background(), &rcsv1.LoadWorkflowRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-other"}, Workflow: wf, LuaSourceUtf8: b,
	}); status.Code(err) != codes.PermissionDenied ||
		!strings.Contains(status.Convert(err).Message(), "SITE_ACCESS_DENIED") {
		t.Errorf("越权站点应拒绝, got %v", err)
	}
	// 越权求值：调用方站点不在白名单 → 拒绝。
	req := evalReq(wf, nil, 1000, "ev-1")
	req.Context = &rcsv1.RequestContext{SiteId: "site-other", RequestId: "R2"}
	if _, err := svc.EvaluateNextStep(context.Background(), req); err == nil {
		t.Errorf("越权求值应拒绝")
	} else if status.Code(err) != codes.PermissionDenied {
		t.Errorf("越权求值应 PermissionDenied, got %v", err)
	}
}

// TestEvaluateEventAndInputInjection 事件与输入注入脚本可读。
func TestEvaluateEventAndInputInjection(t *testing.T) {
	rt := NewRuntime(Options{})
	src := `
local ev = rcs.events[1]
if ev and ev.eventType == "gate_handshake" and ev.subjectId == "gate-1" then
  rcs.step("through", "gate.request_passage", { vehicleId = rcs.inputs.vehicleId, passageResourceId = "gate-1" })
else
  rcs.step("waiting", "gate.request_passage", {})
end
`
	wf := loadOK(t, rt, "wf-evt", "r1", src)
	req := evalReq(wf, nil, 1000, "ev-1")
	req.Inputs = mustStruct(map[string]any{"vehicleId": "AGV-1"})
	req.ConfirmedEvents = []*rcsv1.WorkflowEvent{
		{EventId: "e1", EventType: "gate_handshake", SubjectId: "gate-1"},
	}
	reply, err := rt.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("求值失败: %v", err)
	}
	if reply.GetStep().GetKey() != "through" {
		t.Errorf("事件驱动分支失败，步骤 %s", reply.GetStep().GetKey())
	}
	params := reply.GetAction().GetParameters().GetFields()
	if params["vehicleId"].GetStringValue() != "AGV-1" {
		t.Errorf("输入注入失败: %v", params)
	}
}

// TestSandboxNoSystemAccess 沙箱边界：无 io/os/动态加载入口。
func TestSandboxNoSystemAccess(t *testing.T) {
	rt := NewRuntime(Options{})
	cases := []string{
		`local f = io.open("/etc/passwd"); rcs.step("x", "y", {})`,
		`os.execute("ls"); rcs.step("x", "y", {})`,
		`loadstring("return 1")(); rcs.step("x", "y", {})`,
	}
	for _, src := range cases {
		wf := loadOK(t, rt, "wf-sandbox-"+src[:4], "r1", src)
		_, err := rt.Evaluate(context.Background(), evalReq(wf, nil, 1000, "ev"))
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("沙箱应拦截系统访问 (%s...), got %v", src, err)
		}
	}
}
