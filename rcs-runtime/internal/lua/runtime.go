package lua

// Lua 流程运行器（D10）：脚本加载与缓存、ABI/摘要校验、沙箱求值、预算
// 与输出规模控制。脚本只计算下一步意图（05智能充电算法插件与Lua.md §3），
// 业务状态由 rcs-core 复核后原子提交，运行器本身无状态变更。

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// ABI 是 rcs-lua 与脚本约定的运行时 ABI 版本；脚本声明的 ABI 不匹配时拒绝加载。
const ABI = "rcs.lua.v1"

// 预算与规模默认值（08契约 §2：Lua 评估默认 100 ms，站点上限可覆盖）。
const (
	defaultBudgetMs  = 100
	defaultMaxBudget = 2000
	defaultMaxOutput = 256 << 10 // 256 KiB：检查点与意图输出上限
	defaultMaxScript = 1 << 20   // 1 MiB：脚本源码上限
)

// Options 是运行器构造选项；零值使用默认预算与规模限制。
type Options struct {
	MaxBudgetMs int // 单次求值预算上限
	MaxOutput   int // 检查点/意图输出规模上限
	MaxScript   int // 脚本源码字节上限
}

// Runtime 缓存已加载脚本并按版本复用（08契约 §6）：重放同版本同摘要复用缓存，
// 内容或 ABI 不匹配拒绝加载；缓存重启后由核心按任务固定的 WorkflowRef 重载。
type Runtime struct {
	mu    sync.Mutex
	cache map[string]*cachedScript // key = workflowId|workflowRevision
	opts  Options
}

type cachedScript struct {
	ref      *rcsv1.WorkflowRef
	source   []byte
	loadedAt time.Time
}

// NewRuntime 构造运行器；opts 全零时应用默认限制。
func NewRuntime(opts Options) *Runtime {
	if opts.MaxBudgetMs <= 0 {
		opts.MaxBudgetMs = defaultMaxBudget
	}
	if opts.MaxOutput <= 0 {
		opts.MaxOutput = defaultMaxOutput
	}
	if opts.MaxScript <= 0 {
		opts.MaxScript = defaultMaxScript
	}
	return &Runtime{cache: make(map[string]*cachedScript), opts: opts}
}

// cacheKey 按工作流版本固定缓存条目。
func cacheKey(workflowID, revision string) string {
	return workflowID + "|" + revision
}

// LoadWorkflow 校验 ABI 与源码摘要并按版本缓存（08契约 §6）。
func (r *Runtime) LoadWorkflow(req *rcsv1.LoadWorkflowRequest) (*rcsv1.LoadWorkflowReply, error) {
	ref := req.GetWorkflow()
	if ref == nil || ref.GetWorkflowId() == "" || ref.GetWorkflowRevision() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 workflowId 或 workflowRevision")
	}
	if ref.GetRuntimeAbi() != ABI {
		return nil, status.Error(codes.InvalidArgument,
			"WORKFLOW_ABI_MISMATCH: 脚本 ABI "+ref.GetRuntimeAbi()+" 与本运行器 "+ABI+" 不匹配")
	}
	source := req.GetLuaSourceUtf8()
	if len(source) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 脚本源码为空")
	}
	if len(source) > r.opts.MaxScript {
		return nil, status.Error(codes.InvalidArgument,
			fmt.Sprintf("INVALID_REQUEST: 脚本超过 %d 字节上限", r.opts.MaxScript))
	}
	// 摘要校验：sourceSha256 必须等于源码的 SHA-256，否则拒绝加载（坏摘要）。
	digest := sha256.Sum256(source)
	if !bytesEqualDigest(digest[:], ref.GetSourceSha256()) {
		return nil, status.Error(codes.InvalidArgument, "WORKFLOW_DIGEST_MISMATCH: 源码摘要不匹配")
	}

	key := cacheKey(ref.GetWorkflowId(), ref.GetWorkflowRevision())
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.cache[key]; ok {
		// 同版本重放：摘要一致复用缓存；内容或 ABI 不一致拒绝加载。
		if cur.ref.GetRuntimeAbi() == ref.GetRuntimeAbi() &&
			bytesEqualDigest(cur.ref.GetSourceSha256(), ref.GetSourceSha256()) {
			return &rcsv1.LoadWorkflowReply{Workflow: cur.ref}, nil
		}
		return nil, status.Error(codes.AlreadyExists,
			"IDEMPOTENCY_CONFLICT: 同版本工作流内容或 ABI 与缓存不一致")
	}
	r.cache[key] = &cachedScript{ref: ref, source: source, loadedAt: time.Now()}
	return &rcsv1.LoadWorkflowReply{Workflow: ref}, nil
}

// bytesEqualDigest 比较请求摘要（Proto bytes）与计算摘要。
func bytesEqualDigest(got []byte, want []byte) bool {
	if len(want) == 0 {
		return false
	}
	return string(got) == string(want)
}

// Evaluate 在沙箱中求值下一步意图（预算限制、宿主函数隔离、输出规模校验）。
// 执行超时（脚本阻塞/预算耗尽）返回 DEADLINE_EXCEEDED；脚本错误返回
// INVALID_ARGUMENT；脚本未产生意图返回 SCRIPT_NO_INTENT。
func (r *Runtime) Evaluate(ctx context.Context, req *rcsv1.EvaluateNextStepRequest) (*rcsv1.EvaluateNextStepReply, error) {
	ref := req.GetWorkflow()
	if ref == nil || ref.GetWorkflowId() == "" || ref.GetWorkflowRevision() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 workflowId 或 workflowRevision")
	}
	key := cacheKey(ref.GetWorkflowId(), ref.GetWorkflowRevision())
	r.mu.Lock()
	cur := r.cache[key]
	r.mu.Unlock()
	if cur == nil || cur.ref.GetRuntimeAbi() != ABI {
		// 缓存缺失：核心按任务固定的 WorkflowRef 从固定版本重载（08契约 §8）。
		return nil, status.Error(codes.NotFound, "WORKFLOW_NOT_LOADED")
	}

	// 预算：请求预算、脚本/站点上限与调用剩余预算中的较小值（08契约 §2）。
	budget := int(req.GetBudgetMs())
	if budget <= 0 {
		budget = defaultBudgetMs
	}
	if budget > r.opts.MaxBudgetMs {
		budget = r.opts.MaxBudgetMs
	}
	evalCtx, cancel := context.WithTimeout(ctx, time.Duration(budget)*time.Millisecond)
	defer cancel()

	ev := newEvaluator(r, cur.source, req)
	reply, err := ev.run(evalCtx)
	if err != nil {
		if evalCtx.Err() == context.DeadlineExceeded {
			return nil, status.Error(codes.DeadlineExceeded,
				"EVALUATION_TIMEOUT: 脚本在预算 "+fmt.Sprintf("%d", budget)+" ms 内未完成")
		}
		return nil, err
	}
	// 回显稳定标识：预期任务/检查点版本与求值 ID 供核心提交时复核（08契约 §6）。
	reply.ExpectedTaskVersion = req.GetTaskVersion()
	reply.ExpectedCheckpointVersion = req.GetCheckpointVersion()
	reply.EvaluationId = req.GetEvaluationId()
	return reply, nil
}

// ---------- 求值与沙箱 ----------

// evaluator 保存单次求值的宿主状态：沙箱表、已产生意图与下一检查点。
type evaluator struct {
	rt         *Runtime
	source     []byte
	req        *rcsv1.EvaluateNextStepRequest
	L          *lua.LState
	checkpoint *lua.LTable
	intent     any // rcsv1 意图 oneof 值
	step       *rcsv1.StepKey
	intentSet  bool
	scriptErr  error // 宿主函数校验失败（含多意图），求值结束后优先返回
	panicErr   error // 宿主回调 panic，求值结束后检查
}

func newEvaluator(rt *Runtime, source []byte, req *rcsv1.EvaluateNextStepRequest) *evaluator {
	return &evaluator{rt: rt, source: source, req: req}
}

// run 执行脚本并构造下一步意图响应。
func (ev *evaluator) run(ctx context.Context) (*rcsv1.EvaluateNextStepReply, error) {
	// 沙箱状态：仅打开受限语言库，文件/网络/系统库不加载（05 §3）。
	L := lua.NewState(lua.Options{SkipOpenLibs: true})
	ev.L = L
	// 关闭由独立闭包包住：库内部在带上下文中断后清理可能再次触发 panic，
	// 内层 recover 保证关闭阶段的异常不打断业务错误返回。
	defer func() {
		func() {
			defer func() { _ = recover() }()
			L.Close()
		}()
	}()
	for _, open := range []func(*lua.LState) int{lua.OpenBase, lua.OpenTable, lua.OpenString, lua.OpenMath} {
		open(L)
	}
	disableDangerousGlobals(L)
	L.SetContext(ctx)

	ev.registerHost(L)
	fn, err := L.LoadString(string(ev.source))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "SCRIPT_LOAD_ERROR: "+err.Error())
	}
	// 捕获 panic（宿主函数或转换异常）转业务错误，避免打穿调用边界。
	defer func() {
		if p := recover(); p != nil {
			ev.panicErr = fmt.Errorf("运行器 panic: %v", p)
		}
	}()
	// Protect=true 走 PCall 路径：Lua 错误（含上下文预算中断）转 error 返回，
	// 不向调用方逃逸 panic（预算到期见 EVALUATION_TIMEOUT）。
	err = L.CallByParam(lua.P{Fn: fn, NRet: 0, Protect: true})
	if err != nil {
		return nil, ev.evalErr(err)
	}
	if ev.panicErr != nil {
		return nil, status.Error(codes.Internal, "INTERNAL_ERROR: "+ev.panicErr.Error())
	}
	if ev.scriptErr != nil {
		return nil, status.Error(codes.InvalidArgument, ev.scriptErr.Error())
	}
	if !ev.intentSet {
		return nil, status.Error(codes.InvalidArgument,
			"SCRIPT_NO_INTENT: 脚本未产生下一步意图")
	}

	next, err := ev.nextCheckpoint()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "SCRIPT_ERROR: "+err.Error())
	}
	if out, err := protojson.Marshal(next); err == nil && len(out) > ev.rt.opts.MaxOutput {
		return nil, status.Error(codes.InvalidArgument,
			fmt.Sprintf("SCRIPT_ERROR: 检查点超过 %d 字节输出上限", ev.rt.opts.MaxOutput))
	}
	reply := &rcsv1.EvaluateNextStepReply{Step: ev.step, NextCheckpoint: next}
	switch t := ev.intent.(type) {
	case *rcsv1.WorkflowActionIntent:
		reply.Intent = &rcsv1.EvaluateNextStepReply_Action{Action: t}
	case *rcsv1.WorkflowReservationIntent:
		reply.Intent = &rcsv1.EvaluateNextStepReply_Reserve{Reserve: t}
	case *rcsv1.WorkflowWaitIntent:
		reply.Intent = &rcsv1.EvaluateNextStepReply_Wait{Wait: t}
	case *rcsv1.WorkflowCompletionIntent:
		reply.Intent = &rcsv1.EvaluateNextStepReply_Complete{Complete: t}
	}
	return reply, nil
}

// evalErr 把 Lua 执行错误映射为业务错误；预算到期由调用方按 ctx 判定。
func (ev *evaluator) evalErr(err error) error {
	var luErr *lua.ApiError
	if errors.As(err, &luErr) && strings.Contains(luErr.Error(), "SCRIPT_MULTIPLE_INTENTS") {
		return status.Error(codes.InvalidArgument, "SCRIPT_MULTIPLE_INTENTS: 每次求值只能产生一个意图")
	}
	if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") {
		return status.Error(codes.DeadlineExceeded, "EVALUATION_TIMEOUT: 脚本被预算截止时间终止")
	}
	return status.Error(codes.InvalidArgument, "SCRIPT_EVALUATION_ERROR: "+err.Error())
}

// disableDangerousGlobals 关闭 base 库中的文件/动态加载入口，保持沙箱边界。
func disableDangerousGlobals(L *lua.LState) {
	for _, name := range []string{"dofile", "loadfile", "loadstring", "load", "collectgarbage", "require"} {
		L.SetGlobal(name, lua.LNil)
	}
	L.SetGlobal("print", lua.LNil)
}

// registerHost 注入宿主环境：rcs 表承载业务函数与求值输入。
func (ev *evaluator) registerHost(L *lua.LState) {
	rcs := L.NewTable()
	L.SetGlobal("rcs", rcs)
	// 只读输入：当前检查点（可改写，最终合并为下一检查点）、输入、已确认事件。
	cp, err := structToLua(L, ev.req.GetCheckpoint())
	if err != nil {
		cp = L.NewTable()
	}
	ev.checkpoint, _ = cp.(*lua.LTable)
	if ev.checkpoint == nil {
		ev.checkpoint = L.NewTable()
	}
	inputs, _ := structToLua(L, ev.req.GetInputs())
	if inputs == lua.LNil {
		inputs = L.NewTable() // 无输入时注入空表，脚本访问不报错
	}
	events, _ := eventsToLua(L, ev.req.GetConfirmedEvents())
	rcs.RawSetString("checkpoint", ev.checkpoint)
	rcs.RawSetString("inputs", inputs)
	rcs.RawSetString("events", events)
	rcs.RawSetString("taskId", lua.LString(ev.req.GetTaskId()))
	rcs.RawSetString("replaySeed", lua.LNumber(ev.req.GetReplaySeed()))
	rcs.RawSetString("step", L.NewFunction(ev.fnStep))
	rcs.RawSetString("compensate", L.NewFunction(ev.fnCompensate))
	rcs.RawSetString("reserve", L.NewFunction(ev.fnReserve))
	rcs.RawSetString("wait", L.NewFunction(ev.fnWait))
	rcs.RawSetString("complete", L.NewFunction(ev.fnComplete))
}

// setIntent 记录唯一意图；重复调用记脚本错误（每次求值一个意图）。
// 宿主函数内不使用 RaiseError（其栈回溯在嵌套宿主调用下不稳定），
// 错误先记录，脚本执行结束后由 run 统一返回。
func (ev *evaluator) setIntent(intent any, step *rcsv1.StepKey) {
	if ev.intentSet {
		ev.fail("SCRIPT_MULTIPLE_INTENTS: 每次求值只能产生一个意图")
		return
	}
	ev.intent = intent
	ev.step = step
	ev.intentSet = true
}

// fail 记录宿主函数校验错误（首次记录，后续忽略）。
func (ev *evaluator) fail(msg string) {
	if ev.scriptErr == nil {
		ev.scriptErr = errors.New(msg)
	}
}

// structToLua 把 Struct 转为 Lua 表；空输入返回 nil。
func structToLua(L *lua.LState, s *structpb.Struct) (lua.LValue, error) {
	if s == nil {
		return lua.LNil, nil
	}
	raw, err := protojson.Marshal(s)
	if err != nil {
		return nil, err
	}
	return jsonToLua(L, raw)
}

// eventsToLua 把已确认事件列表转为 Lua 表（数组）。
func eventsToLua(L *lua.LState, events []*rcsv1.WorkflowEvent) (lua.LValue, error) {
	t := L.NewTable()
	for i, e := range events {
		row := L.NewTable()
		row.RawSetString("eventId", lua.LString(e.GetEventId()))
		row.RawSetString("eventType", lua.LString(e.GetEventType()))
		row.RawSetString("subjectId", lua.LString(e.GetSubjectId()))
		payload, err := structToLua(L, e.GetPayload())
		if err == nil {
			row.RawSetString("payload", payload)
		}
		t.RawSetInt(i+1, row)
	}
	return t, nil
}

// nextCheckpoint 把脚本改写后的检查点表转回 Struct。
func (ev *evaluator) nextCheckpoint() (*structpb.Struct, error) {
	raw, err := luaToJSON(ev.L, ev.checkpoint, make(map[*lua.LTable]bool))
	if err != nil {
		return nil, err
	}
	s := &structpb.Struct{}
	if err := protojson.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	return s, nil
}

// luaArgString 取 Lua 字符串参数；缺省返回空串。
func luaArgString(v lua.LValue) string {
	if s, ok := v.(lua.LString); ok {
		return string(s)
	}
	return ""
}

// luaArgTime 解析 RFC3339 时间参数；缺省返回 nil。
func luaArgTime(v lua.LValue) (*timestamppb.Timestamp, error) {
	if v == lua.LNil {
		return nil, nil
	}
	s := luaArgString(v)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("时间参数 %q 不是 RFC3339: %v", s, err)
	}
	return timestamppb.New(t), nil
}

// luaTableToStrings 把 Lua 表（字符串数组）转 Go 字符串切片；单个字符串兼容。
func luaTableToStrings(v lua.LValue) ([]string, error) {
	switch t := v.(type) {
	case *lua.LTable:
		var out []string
		t.ForEach(func(_, val lua.LValue) {
			if s, ok := val.(lua.LString); ok {
				out = append(out, string(s))
			}
		})
		return out, nil
	case lua.LString:
		return []string{string(t)}, nil
	default:
		return nil, fmt.Errorf("期望字符串列表")
	}
}

// luaTableToStruct 把 Lua 参数表转 Struct；nil/非表返回空 Struct。
func luaTableToStruct(L *lua.LState, v lua.LValue) (*structpb.Struct, error) {
	if v == lua.LNil {
		return &structpb.Struct{}, nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("参数必须是表")
	}
	raw, err := luaToJSON(L, t, make(map[*lua.LTable]bool))
	if err != nil {
		return nil, err
	}
	s := &structpb.Struct{}
	if err := protojson.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	return s, nil
}

// ---------- 宿主业务函数 ----------

// fnStep 声明下一步动作步骤：rcs.step(key, actionType, params)。
func (ev *evaluator) fnStep(L *lua.LState) int {
	key := luaArgString(L.Get(1))
	actionType := luaArgString(L.Get(2))
	if key == "" || actionType == "" {
		ev.fail("SCRIPT_ERROR: rcs.step 缺少 key 或 actionType")
		return 0
	}
	params, err := luaTableToStruct(L, L.Get(3))
	if err != nil {
		ev.fail("SCRIPT_ERROR: rcs.step 参数非法: " + err.Error())
		return 0
	}
	intent := &rcsv1.WorkflowActionIntent{
		ActionType:       actionType,
		TargetResourceId: params.GetFields()["targetResourceId"].GetStringValue(),
		Parameters:       params,
	}
	ev.setIntent(intent, &rcsv1.StepKey{Key: key, Iteration: 1})
	return 0
}

// fnCompensate 声明关联原步骤的补偿动作：rcs.compensate(stepId, actionType, params)。
func (ev *evaluator) fnCompensate(L *lua.LState) int {
	stepID := luaArgString(L.Get(1))
	actionType := luaArgString(L.Get(2))
	if stepID == "" || actionType == "" {
		ev.fail("SCRIPT_ERROR: rcs.compensate 缺少 stepId 或 actionType")
		return 0
	}
	params, err := luaTableToStruct(L, L.Get(3))
	if err != nil {
		ev.fail("SCRIPT_ERROR: rcs.compensate 参数非法: " + err.Error())
		return 0
	}
	stepKey := "compensate." + stepID
	compStep := stepID
	intent := &rcsv1.WorkflowActionIntent{
		ActionType:        actionType,
		TargetResourceId:  params.GetFields()["targetResourceId"].GetStringValue(),
		Parameters:        params,
		CompensatesStepId: &compStep,
	}
	ev.setIntent(intent, &rcsv1.StepKey{Key: stepKey, Iteration: 1})
	return 0
}

// fnReserve 声明资源保留意图：rcs.reserve(resources, waitUntil)。
func (ev *evaluator) fnReserve(L *lua.LState) int {
	resources, err := luaTableToStrings(L.Get(1))
	if err != nil || len(resources) == 0 {
		ev.fail("SCRIPT_ERROR: rcs.reserve 需要非空资源列表")
		return 0
	}
	until, err := luaArgTime(L.Get(2))
	if err != nil {
		ev.fail("SCRIPT_ERROR: rcs.reserve 时间非法: " + err.Error())
		return 0
	}
	intent := &rcsv1.WorkflowReservationIntent{ResourceIds: resources, WaitUntil: until}
	ev.setIntent(intent, &rcsv1.StepKey{Key: "reserve", Iteration: 1})
	return 0
}

// fnWait 声明等待事件意图：rcs.wait(eventType, subjectId, waitUntil)。
func (ev *evaluator) fnWait(L *lua.LState) int {
	eventType := luaArgString(L.Get(1))
	if eventType == "" {
		ev.fail("SCRIPT_ERROR: rcs.wait 缺少 eventType")
		return 0
	}
	subjectID := luaArgString(L.Get(2))
	until, err := luaArgTime(L.Get(3))
	if err != nil {
		ev.fail("SCRIPT_ERROR: rcs.wait 时间非法: " + err.Error())
		return 0
	}
	intent := &rcsv1.WorkflowWaitIntent{EventType: eventType, SubjectId: subjectID, WaitUntil: until}
	ev.setIntent(intent, &rcsv1.StepKey{Key: "wait." + eventType, Iteration: 1})
	return 0
}

// fnComplete 声明终态意图：rcs.complete(succeeded, code, message)。
func (ev *evaluator) fnComplete(L *lua.LState) int {
	succeeded := lua.LVAsBool(L.Get(1))
	code := luaArgString(L.Get(2))
	message := luaArgString(L.Get(3))
	intent := &rcsv1.WorkflowCompletionIntent{Succeeded: &succeeded}
	if code != "" || message != "" {
		intent.Reason = &rcsv1.Issue{Code: code, Message: message}
	}
	ev.setIntent(intent, &rcsv1.StepKey{Key: "complete", Iteration: 1})
	return 0
}
