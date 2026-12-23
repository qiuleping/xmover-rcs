package core

// 站点调度与命令工作者（Q01 生产闭环）：从 rcs-core 正式入口启动，轮询可调度
// 任务调用调度器分配车辆与首段资源，驱动 Lua 工作流求值/提交，按命令意图经
// DeviceEvents 许可复核后下发机器人或外设适配器，并在收到设备执行证据后推进
// 下一步骤直至任务终态（释放资源占用并写入 WMS 回传 Outbox）。
//
// 幂等与恢复：任务状态推进、工作流检查点、命令意图、发送尝试均持久化；
// 工作者重启后从任务当前状态、检查点与命令结果继续，同一命令 ID 重发不重复
// 产生物理动作（适配器与现场按协议去重）。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/devicecore"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 工作流 ABI 与默认流程标识（内置 load → wait → unload 逐步动作映射）。
const (
	workerWorkflowABI        = "rcs.lua.v1"
	defaultWorkerWorkflowID  = "builtin.load-wait-unload"
	defaultWorkerWorkflowRev = "r1"
)

// defaultWorkerWorkflowSource 是生产默认站点流程脚本：按 WMS 有序动作逐步
// 生成意图；LOAD/UNLOAD 映射为车辆即时动作，WAIT 为本地等待步骤（无设备动作）。
var defaultWorkerWorkflowSource = []byte(`
-- 默认站点任务流程：按 WMS 有序动作逐步生成设备命令意图。
local actions = rcs.inputs.actions or {}
local idx = (rcs.checkpoint.index or 0) + 1
if idx > #actions then
  rcs.complete(true)
  return
end
local a = actions[idx]
rcs.checkpoint.index = idx
if a.type == "WAIT" then
  rcs.step("wait-" .. tostring(idx), "task.wait", {
    station = a.station or "", layer = a.layer or 0
  })
elseif a.type == "LOAD" or a.type == "UNLOAD" then
  rcs.step(string.lower(a.type) .. "-" .. tostring(idx), "robot." .. string.lower(a.type), {
    station = a.station or "", layer = a.layer or 0, vehicle = rcs.inputs.vehicleId or ""
  })
else
  rcs.step("unsupported-" .. tostring(idx), "task.unsupported", {
    station = a.station or "", actionType = a.type or ""
  })
end
`)

// WorkerConfig 是站点工作者配置：核心存储与调度引擎、外部 Lua/机器人/外设
// 客户端、轮询间隔与默认工作流脚本（可由部署配置覆盖脚本内容）。
type WorkerConfig struct {
	SiteID      string
	Interval    time.Duration
	CommandTTL  time.Duration
	ResendAfter time.Duration
	// ResendBudget 是同一 (taskId, stepKey, commandId) 连续许可失败的硬上限：
	// 用尽后冻结对账（写 frozen 台账 + 告警，任务保持 RUNNING，不写失败终态）。
	// 0 表示默认 8 次/步骤。
	ResendBudget int
	// SegmentStallTimeout 是段末停摆恢复阈值：车辆已到段末、适配器在该时长内仍无
	// 终态证据时，告警并确认本段、创建续段意图（新订单键/新命令重派）。只对
	// partial 段生效（末段不重派，避免重复物理动作）；0 表示 max(5*ResendAfter, 10s)。
	SegmentStallTimeout time.Duration
	WorkflowID          string
	WorkflowRevision    string
	WorkflowSource      []byte
	// MaintainInterval 是交通兜底维护周期（撤销超窗未放行预约、解除等待闭环）。
	// 与调度轮询解耦：按周期触发，后台执行，不阻塞调度主循环。
	MaintainInterval time.Duration
	// MaintainTimeout 是单次兜底维护（一次撤销或一次死锁检测）的事务预算。
	MaintainTimeout time.Duration
	// PositionMaxAge 是订单编译可接受的可信位姿最大年龄（R04：过期定位按未知
	// 处理并拒绝下发）；0 表示不按年龄过滤（仅用于纯单元测试夹具）。
	PositionMaxAge time.Duration
	// OrderContractMode 是订单契约模式（Q1 站点开关）：
	//   observe = 只记录“本应拒绝/本应转对账”的证据不足判定，业务推进保持旧行为；
	//   enforce = 按新语义处理（证据不足冻结命令并转对账，不重发）。
	// 协议层成功判定本身不随该开关放宽（23Q0 §2.1 是无条件收紧）。
	OrderContractMode OrderContractMode
	Lua               rcsv1.LuaRuntimeClient
	Robot             rcsv1.RobotAdapterClient
	Periph            rcsv1.PeripheralAdapterClient
	Logger            *slog.Logger
}

// OrderContractMode 是订单契约兼容窗口的站点开关（observe / enforce）。
// 与适配器共用 devicecore 的同一份定义与解析，避免默认值漂移。
type OrderContractMode = devicecore.OrderContractMode

const (
	// OrderContractObserve 是默认模式：记录证据不足判定，不改业务结果。
	OrderContractObserve = devicecore.OrderContractObserve
	// OrderContractEnforce 按新语义处理：证据不足即冻结对账，禁止“停车即成功”。
	OrderContractEnforce = devicecore.OrderContractEnforce
)

// ParseOrderContractMode 解析站点开关取值；空值取默认 observe，非法值报错。
func ParseOrderContractMode(raw string) (OrderContractMode, error) {
	mode, err := devicecore.ParseOrderContractMode(raw)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "INVALID_CONFIG: %v", err)
	}
	return mode, nil
}

// enforceOrderContract 判断站点是否按新订单契约语义处理证据不足。
func (w *Worker) enforceOrderContract() bool {
	return w.cfg.OrderContractMode == OrderContractEnforce
}

// Worker 是站点调度与命令工作者：串行推进单站点调度、任务流程与命令下发。
type Worker struct {
	cfg   WorkerConfig
	st    *Store
	sched *Scheduler

	workflow       *rcsv1.WorkflowRef
	workflowDigest []byte
	workflowLoaded bool

	// maintainBusy 保证交通兜底维护单飞：上一轮未结束时跳过本次触发，
	// 避免与调度主循环或自身并发写预约/等待图。nextMaintain 仅在 Run 的
	// tick 协程内读写，无需加锁；maintainWG 用于停止时等待在途维护收尾。
	maintainBusy atomic.Bool
	maintainWG   sync.WaitGroup
	nextMaintain time.Time

	// typedOrderCache 缓存每台车是否接受类型化订单（30 秒），避免每个调度
	// 周期都调用探测；无法确认能力时退回基础动作，保持旧车型可用。
	typedOrderCache map[string]typedOrderCapability
	// contractLedgerSeen 是契约台账限频表（模式|任务|命令 → 最近落库时间）。
	contractLedgerSeen map[string]time.Time
	// deadlockSig 是上一轮已审计的死锁处置签名：同域同环（节点集合归一化）只记一次，
	// 环成员或处置结果变化才再记；闭环消失后清空，同环再出现仍会记录。
	deadlockSigMu sync.Mutex
	deadlockSig   string
}

// typedOrderCapability 是类型化订单能力探测结果与时间。
type typedOrderCapability struct {
	supported bool
	at        time.Time
}

// NewWorker 构造站点工作者并校验必填依赖（站点、存储、调度器与 Lua 客户端）。
func NewWorker(st *Store, sched *Scheduler, cfg WorkerConfig) (*Worker, error) {
	if cfg.SiteID == "" || st == nil || sched == nil || cfg.Lua == nil {
		return nil, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 工作者缺少站点、存储、调度器或 Lua 客户端")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 200 * time.Millisecond
	}
	if cfg.CommandTTL <= 0 {
		cfg.CommandTTL = 30 * time.Second
	}
	if cfg.ResendAfter <= 0 {
		cfg.ResendAfter = 2 * time.Second
	}
	if cfg.ResendBudget <= 0 {
		cfg.ResendBudget = defaultResendBudget
	}
	if cfg.SegmentStallTimeout <= 0 {
		cfg.SegmentStallTimeout = 5 * cfg.ResendAfter
		if cfg.SegmentStallTimeout < 10*time.Second {
			cfg.SegmentStallTimeout = 10 * time.Second
		}
	}
	if cfg.MaintainInterval <= 0 {
		cfg.MaintainInterval = 5 * time.Second
	}
	if cfg.MaintainTimeout <= 0 {
		cfg.MaintainTimeout = 3 * time.Second
	}
	if cfg.PositionMaxAge <= 0 {
		// 订单编译默认拒绝 60 秒以上的旧定位（R04 起点新鲜度）。
		cfg.PositionMaxAge = 60 * time.Second
	}
	if cfg.OrderContractMode == "" {
		cfg.OrderContractMode = OrderContractObserve
	}
	if cfg.WorkflowID == "" {
		cfg.WorkflowID = defaultWorkerWorkflowID
	}
	if cfg.WorkflowRevision == "" {
		cfg.WorkflowRevision = defaultWorkerWorkflowRev
	}
	if len(cfg.WorkflowSource) == 0 {
		cfg.WorkflowSource = defaultWorkerWorkflowSource
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	sum := sha256.Sum256(cfg.WorkflowSource)
	return &Worker{
		cfg: cfg, st: st, sched: sched,
		workflowDigest:  sum[:],
		typedOrderCache: make(map[string]typedOrderCapability),
	}, nil
}

// supportsTypedOrder 探测机器人适配器的类型化订单能力（30 秒缓存）。
// 探测失败按不支持处理并退回基础设备动作，避免老车型被适配器门禁拒绝。
func (w *Worker) supportsTypedOrder(ctx context.Context, deviceID string) bool {
	if w.cfg.Robot == nil {
		return false
	}
	if cap, ok := w.typedOrderCache[deviceID]; ok && time.Since(cap.at) < 30*time.Second {
		return cap.supported
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	caps, err := w.cfg.Robot.GetCapabilities(callCtx, &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: w.cfg.SiteID}, DeviceId: deviceID,
	})
	supported := err == nil && caps.GetSupportsTypedOrder()
	if err != nil {
		w.cfg.Logger.Warn("typed order capability probe failed", "deviceId", deviceID,
			"error", err.Error(), "fallback", "robotAction")
	}
	w.typedOrderCache[deviceID] = typedOrderCapability{supported: supported, at: time.Now()}
	return supported
}

// deviceDedupCapability 返回设备的“结果可查 + 可去重”能力（R05）：
//   - query：设备能对已下发命令给出可信执行结果（CanQueryResult）；
//   - dedup：设备/动作支持按同一命令 ID 幂等去重（CanDeduplicate）。
//
// 未知结果的重发只在两者同时成立时允许；任一不能证明即冻结对账，不得重发。
//
// 每次重发前都重新探测、不跨协议复用旧结论：协议切换（如 2.1.0 → 3.0.1）后
// 缓存的“可去重”不能证明新协议仍可去重，复用会导致重复物理动作。探测结果的
// 协议版本与上次尝试记录的协议版本不一致时，直接判为不可证明（冻结对账）。
func (w *Worker) deviceDedupCapability(ctx context.Context, isRobot bool,
	deviceID, actionType, protocolVersion string) (query, dedup bool, protocol string) {
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var caps *rcsv1.DeviceCapabilities
	var err error
	if isRobot {
		if w.cfg.Robot == nil {
			return false, false, ""
		}
		caps, err = w.cfg.Robot.GetCapabilities(callCtx, &rcsv1.DeviceRequest{
			Context: &rcsv1.RequestContext{SiteId: w.cfg.SiteID}, DeviceId: deviceID,
		})
	} else {
		if w.cfg.Periph == nil {
			return false, false, ""
		}
		caps, err = w.cfg.Periph.GetCapabilities(callCtx, &rcsv1.DeviceRequest{
			Context: &rcsv1.RequestContext{SiteId: w.cfg.SiteID}, DeviceId: deviceID,
		})
	}
	if err != nil {
		w.cfg.Logger.Warn("dedup capability probe failed", "deviceId", deviceID,
			"actionType", actionType, "error", err.Error())
		return false, false, ""
	}
	// 跨协议重发：上次尝试记录在别的协议版本下，旧结论不能证明新协议可去重。
	if protocolVersion != "" && caps.GetProtocolVersion() != "" &&
		caps.GetProtocolVersion() != protocolVersion {
		w.cfg.Logger.Warn("dedup capability protocol changed",
			"deviceId", deviceID, "actionType", actionType,
			"attemptProtocol", protocolVersion, "currentProtocol", caps.GetProtocolVersion())
		return false, false, caps.GetProtocolVersion()
	}
	for _, action := range caps.GetActions() {
		if action.GetActionType() != actionType {
			continue
		}
		query = action.GetCanQueryResult()
		dedup = action.GetCanDeduplicate()
		return query, dedup, caps.GetProtocolVersion()
	}
	return false, false, caps.GetProtocolVersion()
}

// isSegmentHoldError 判断订单编译错误是否为“下一段授权暂不可得”（D+A 保持态）：
// 这类错误不推进任务状态、不重发，只做限频告警。
func isSegmentHoldError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, orderErrSegmentHold)
}

// freezeLegacyGeometry 冻结“在途但无地图几何”的历史占位订单（D+A）：两种契约
// 模式都不重发；enforce 落冻结结果转对账，observe 只记“本应冻结”台账。
func (w *Worker) freezeLegacyGeometry(ctx context.Context, taskID string,
	it *workerIntent, deviceID, actionType string) error {
	mode := w.cfg.OrderContractMode
	if mode == "" {
		mode = OrderContractObserve
	}
	result := "would_freeze"
	if w.enforceOrderContract() {
		result = "frozen"
	}
	w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID, mode, result,
		orderErrPoseGeometry)
	w.cfg.Logger.Warn("in-flight order without map geometry frozen for reconciliation",
		"taskId", taskID, "deviceId", deviceID, "commandId", it.commandID,
		"actionType", actionType, "reason", orderErrPoseGeometry,
		"ledger", result, "orderContractMode", string(mode))
	if !w.enforceOrderContract() {
		return nil
	}
	return w.st.setIntentResultLocal(ctx, w.cfg.SiteID, taskID, it.intentID, cmdUnknown)
}

// freezeUnknownResult 冻结未知结果的对账（R05）：不重发、不推进序号，只把命令
// 结果标记为未知并保留证据，等待人工/后续对账，避免重复物理动作。
//
// 站点开关处置（23Q0 §3）：enforce 记录并落“冻结”结果；observe 只记录
// “本应冻结”台账、不改业务结果（但仍不重发，安全底线不下调）。
func (w *Worker) freezeUnknownResult(ctx context.Context, taskID string, it *workerIntent,
	deviceID, actionType string, isRobot bool) error {
	mode := w.cfg.OrderContractMode
	if mode == "" {
		mode = OrderContractObserve
	}
	result := "would_freeze"
	if w.enforceOrderContract() {
		result = "frozen"
	}
	// 台账按（模式, 任务, 命令）限频，避免每个调度周期重复落库。
	if w.contractLedgerAllowed(mode, taskID, it.commandID) {
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID, mode, result,
			"DEDUP_UNPROVEN")
		w.cfg.Logger.Warn("unknown result frozen for reconciliation", "taskId", taskID,
			"deviceId", deviceID, "commandId", it.commandID, "actionType", actionType,
			"reason", "DEDUP_UNPROVEN", "ledger", result, "orderContractMode", string(mode))
	}
	if !w.enforceOrderContract() {
		// observe：不改写命令结果（只记“本应冻结”），但同样不得重发。
		return nil
	}
	return w.st.FreezeIntentResult(ctx, w.cfg.SiteID, taskID, it.intentID)
}

// contractLedgerDedupWindow 是同一（模式, 任务, 命令）契约台账的限频窗口。
const contractLedgerDedupWindow = 30 * time.Second

// contractLedgerAllowed 判断本次契约台账是否需要落库（窗口内同键只落一条）。
func (w *Worker) contractLedgerAllowed(mode OrderContractMode, taskID, commandID string) bool {
	key := string(mode) + "|" + taskID + "|" + commandID
	now := time.Now()
	if w.contractLedgerSeen == nil {
		w.contractLedgerSeen = make(map[string]time.Time)
	}
	if last, ok := w.contractLedgerSeen[key]; ok && now.Sub(last) < contractLedgerDedupWindow {
		return false
	}
	w.contractLedgerSeen[key] = now
	return true
}

const (
	// defaultResendBudget 是同一 (taskId, stepKey, commandId) 连续许可失败的默认上限。
	defaultResendBudget = 8
	// resendBackoffCap 是许可失败指数退避的上限：无论失败多少次，两次重派之间
	// 至少间隔该时长，避免长时间不可达时仍按固定短周期反复登记发送尝试。
	resendBackoffCap = 30 * time.Second
	// permitResendBudgetReason 是预算用尽冻结对账的台账原因码。
	permitResendBudgetReason = "PERMIT_RESEND_BUDGET_EXHAUSTED"
)

// permitResendBackoff 返回连续第 failures 次许可失败后的下次重派间隔：
// min(ResendAfter × 2^(failures-1), 30s)；failures<=0 时退回 ResendAfter。
func permitResendBackoff(base time.Duration, failures int) time.Duration {
	if failures < 1 {
		return base
	}
	delay := base
	for i := 1; i < failures; i++ {
		if delay >= resendBackoffCap/2 {
			return resendBackoffCap
		}
		delay *= 2
	}
	if delay > resendBackoffCap {
		delay = resendBackoffCap
	}
	return delay
}

// permitRetryGate 是许可失败后的重派闸（许可不可达退避）：同一
// (taskId, stepKey, commandId) 连续失败按指数退避重派，预算用尽即冻结对账。
//
// 许可复核由核心在每次发送尝试上重新发起，适配器侧不重试许可；因此这里必须
// 按“同一命令的连续失败次数”退避，而不是按固定周期无限重派。命令 ID 在整个
// 退避过程中保持不变（只有订单内容变化或换段才会换键），避免每次重派都换一个
// 新命令/新尝试标识绕过重发闸。
func (w *Worker) permitRetryGate(ctx context.Context, taskID, deviceID string,
	it *workerIntent, commandID string, probe bool) (bool, error) {
	if commandID == "" {
		return false, nil
	}
	if probe {
		// 解冻后的受控复核：本轮只复核一次，不受退避/预算拦截；仍失败则下一轮重新冻结。
		return false, nil
	}
	streak, err := w.st.AttemptFailureStreak(ctx, w.cfg.SiteID, deviceID, commandID)
	if err != nil {
		return false, err
	}
	if streak.Count == 0 {
		return false, nil
	}
	if streak.Count >= w.cfg.ResendBudget {
		return true, w.freezePermitUnavailable(ctx, taskID, deviceID, it, streak.Count)
	}
	if delay := permitResendBackoff(w.cfg.ResendAfter, streak.Count); !streak.LastAt.IsZero() &&
		time.Since(streak.LastAt) < delay {
		return true, nil
	}
	return false, nil
}

// freezePermitUnavailable 在许可失败预算用尽时冻结命令对账：把命令结果置为 frozen
// 并写 frozen 台账、告警。任务保持 RUNNING（不写失败终态），停止高频重派；冻结不是
// 单向门，由 probeFrozenIntent 在复核时点解冻重试（许可恢复即继续派发）。
func (w *Worker) freezePermitUnavailable(ctx context.Context, taskID, deviceID string,
	it *workerIntent, failures int) error {
	changed, err := w.st.FreezePermitIntent(ctx, w.cfg.SiteID, taskID, it.intentID)
	if err != nil {
		return err
	}
	if changed && w.contractLedgerAllowed(w.cfg.OrderContractMode, taskID,
		"permit-budget:"+it.commandID) {
		w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
			w.cfg.OrderContractMode, "frozen", permitResendBudgetReason)
		w.cfg.Logger.Warn("permit unavailable resend budget exhausted; frozen for reconciliation",
			"taskId", taskID, "deviceId", deviceID, "commandId", it.commandID,
			"stepKey", it.stepKey, "failures", failures, "budget", w.cfg.ResendBudget,
			"reason", permitResendBudgetReason,
			"unfreezeAfter", permitUnfreezeInterval(w.cfg).String())
	}
	return nil
}

// Run 循环执行调度与任务推进，直到上下文取消（可停止、可恢复）。
func (w *Worker) Run(ctx context.Context) {
	w.ensureWorkflow(ctx)
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()
	w.cfg.Logger.Info("core worker started", "siteId", w.cfg.SiteID,
		"interval", w.cfg.Interval.String())
	for {
		select {
		case <-ctx.Done():
			// 等待在途交通兜底维护收尾，避免关闭连接后仍有后台写事务。
			w.maintainWG.Wait()
			w.cfg.Logger.Info("core worker stopped", "siteId", w.cfg.SiteID)
			return
		case <-ticker.C:
			w.tick(w.withWorkerEpoch(ctx))
		}
	}
}

// tick 执行一轮调度与任务推进；单步失败记录日志并等待下一轮重试。
// D18：每轮先复核 dispatch 门禁与生产状态（租约/代次/门禁文件），未放行时
// 整轮跳过，避免停写期或旧主继续提交资源授权与发令。
// 交通兜底维护在独立协程按周期执行，不占用本轮调度时间。
func (w *Worker) tick(ctx context.Context) {
	if err := w.st.authorize(ctx, ha.OpDispatch, "rcs-core-worker"); err != nil {
		w.cfg.Logger.Debug("dispatch gated", "siteId", w.cfg.SiteID, "reason", err.Error())
		return
	}
	if err := w.schedule(ctx); err != nil {
		w.cfg.Logger.Warn("worker schedule failed", "siteId", w.cfg.SiteID, "error", err)
	}
	if err := w.driveTasks(ctx); err != nil {
		w.cfg.Logger.Warn("worker drive failed", "siteId", w.cfg.SiteID, "error", err)
	}
	w.reconcileTrafficAsync(ctx)
}

// reconcileTrafficAsync 按周期触发交通兜底维护，单飞后台执行：
// 到达周期且无在途维护时启动协程，避免阻塞调度主循环；上一轮未结束时跳过，
// 防止重复撤销/重复解除与自身并发。
func (w *Worker) reconcileTrafficAsync(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	if now.Before(w.nextMaintain) {
		return
	}
	w.nextMaintain = now.Add(w.cfg.MaintainInterval)
	if !w.maintainBusy.CompareAndSwap(false, true) {
		return
	}
	w.maintainWG.Add(1)
	go func() {
		defer w.maintainWG.Done()
		defer w.maintainBusy.Store(false)
		w.reconcileTraffic(ctx)
	}()
}

// reconcileTraffic 执行一轮站点交通兜底维护：
//  1. 撤销超窗且无实占的未放行预约（等待超时回收）；
//  2. 检测等待图闭环，撤销闭环内未放行预约并冻结不可解除的域。
//
// 两步各自使用独立超时预算，互不拖累；操作天然幂等（已释放预约/已清等待边不再命中），
// 有实际动作或失败时写审计，空转不产生审计噪声。
func (w *Worker) reconcileTraffic(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	revokeCtx, cancelRevoke := context.WithTimeout(ctx, w.cfg.MaintainTimeout)
	revoked, err := w.st.RevokeExpiredReservations(revokeCtx, w.cfg.SiteID)
	cancelRevoke()
	if err != nil {
		w.cfg.Logger.Warn("traffic revoke expired failed", "siteId", w.cfg.SiteID, "error", err)
		w.auditMaintenance(ctx, "traffic.revoke_expired", auditOutcome(err),
			map[string]any{"error": err.Error()})
	} else if revoked > 0 {
		w.cfg.Logger.Info("traffic expired reservations revoked", "siteId", w.cfg.SiteID,
			"revoked", revoked)
		w.auditMaintenance(ctx, "traffic.revoke_expired", auditResultOK,
			map[string]any{"revoked": revoked})
	}

	resolveCtx, cancelResolve := context.WithTimeout(ctx, w.cfg.MaintainTimeout)
	res, err := w.st.ResolveDeadlocks(resolveCtx, w.cfg.SiteID)
	cancelResolve()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		w.cfg.Logger.Warn("traffic deadlock resolve failed", "siteId", w.cfg.SiteID, "error", err)
		w.auditMaintenance(ctx, "traffic.resolve_deadlocks", auditOutcome(err),
			map[string]any{"error": err.Error()})
		return
	}
	// 持货保护的域级台账：冻结/解冻只在状态变化时各记一条（object_key = domainId），
	// Store 下一轮据此判定在册状态，实现“无持货环即自动解冻”与重复审计收敛。
	for _, domainID := range res.HoldFrozenDomains {
		w.auditMaintenanceObject(ctx, holdDomainFrozenAction, domainID, auditResultOK,
			map[string]any{"domainId": domainID, "heldBlocked": res.HeldBlocked})
	}
	for _, domainID := range res.HoldUnfrozenDomains {
		w.auditMaintenanceObject(ctx, holdDomainUnfrozenAction, domainID, auditResultOK,
			map[string]any{"domainId": domainID})
	}
	// 每轮维护收尾都推进取消处理中的任务（D23，开关关闭时 no-op）：
	// 放在 defer 里覆盖“无闭环 / 签名去重跳过 / 正常记录”三条成功路径。
	defer w.advanceControlTasks(ctx)
	if len(res.Cycles) == 0 {
		w.resetDeadlockSignature()
		return
	}
	// 同域同环只在首次或环成员变化时记录，避免每轮维护重复审计与重复告警。
	if !w.claimDeadlockSignature(res.Signature()) {
		return
	}
	// 审计增持货保护计数（03 §4）：heldBlocked 是含持货的环数，protectedHolders 是
	// 未被撤销的 cargoTransferId 数；observe 另记 would-block 清单（不改变业务结果）。
	detail := map[string]any{
		"cycles": len(res.Cycles), "revokedReservations": len(res.Revoked),
		"frozenDomains": res.Frozen, "waitGraphCargoMode": string(res.Mode),
		"heldBlocked": len(res.HeldBlocked), "protectedHolders": len(res.ProtectedHolders),
	}
	if res.Mode == WaitGraphCargoObserve {
		detail["wouldFreezeDomains"] = res.WouldFreeze
		detail["wouldClearCargoEdges"] = len(res.WouldClearCargoEdges)
		w.cfg.Logger.Warn("traffic deadlock would-block (observe)", "siteId", w.cfg.SiteID,
			"cycles", len(res.Cycles), "heldBlocked", len(res.HeldBlocked),
			"protectedHolders", len(res.ProtectedHolders), "wouldFreezeDomains", res.WouldFreeze)
	} else {
		w.cfg.Logger.Warn("traffic deadlock resolved", "siteId", w.cfg.SiteID,
			"cycles", len(res.Cycles), "revoked", len(res.Revoked), "frozenDomains", res.Frozen)
	}
	if len(res.HeldBlocked) > 0 {
		// 持货保护：不撤持货预约，只能冻结域 + 告警 + 拒绝新受理，处置权交上游裁决（P-45 ③）。
		w.cfg.Logger.Warn("traffic deadlock hold protected", "siteId", w.cfg.SiteID,
			"heldBlocked", res.HeldBlocked, "protectedHolders", res.ProtectedHolders,
			"frozenDomains", res.Frozen)
	}
	w.auditMaintenance(ctx, "traffic.resolve_deadlocks", auditResultOK, detail)
}

// advanceControlTasks 推进取消处理中的任务（D23，开关关闭时 no-op）：
// 停稳证据成立后收敛 CANCELED；载货三条件不齐备则保持 CANCELING 并告警。
func (w *Worker) advanceControlTasks(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	advanceCtx, cancel := context.WithTimeout(ctx, w.cfg.MaintainTimeout)
	defer cancel()
	advanced, err := w.st.AdvanceCancelingTasks(advanceCtx, w.cfg.SiteID)
	if err != nil {
		w.cfg.Logger.Warn("advance canceling tasks failed", "siteId", w.cfg.SiteID,
			"error", err)
		return
	}
	if advanced > 0 {
		w.cfg.Logger.Info("canceling tasks settled", "siteId", w.cfg.SiteID, "count", advanced)
		w.auditMaintenance(ctx, "task.cancel.settle", auditResultOK,
			map[string]any{"settled": advanced})
	}
}

// auditMaintenance 尽力而为地登记兜底维护审计（worker 上下文取消后仍落库）：
// 失败仅记录日志，不影响调度主循环与下一次维护。
func (w *Worker) auditMaintenance(ctx context.Context, action, result string, detail map[string]any) {
	w.auditMaintenanceObject(ctx, action, w.cfg.SiteID, result, detail)
}

// auditMaintenanceObject 与 auditMaintenance 相同，但可指定 objectKey：
// 持货保护域级台账按 domainId 建账，供下一轮判定是否仍需冻结。
func (w *Worker) auditMaintenanceObject(ctx context.Context, action, objectKey, result string,
	detail map[string]any) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	detailJSON := ""
	if raw, err := json.Marshal(detail); err == nil {
		detailJSON = string(raw)
	}
	if err := w.st.RecordAudit(auditCtx, w.cfg.SiteID, &rcsv1.AuditRecord{
		RequestId: newID(), PrincipalId: "core:worker:" + w.cfg.SiteID,
		Action: action, ObjectKey: objectKey, Result: result, Detail: detailJSON,
	}); err != nil {
		w.cfg.Logger.Warn("traffic maintenance audit failed", "action", action, "error", err)
	}
}

// claimDeadlockSignature 认领本轮处置签名：与上一轮相同返回 false（不重复记录）。
func (w *Worker) claimDeadlockSignature(sig string) bool {
	w.deadlockSigMu.Lock()
	defer w.deadlockSigMu.Unlock()
	if w.deadlockSig == sig {
		return false
	}
	w.deadlockSig = sig
	return true
}

// resetDeadlockSignature 在闭环消失后清空签名：同环再次出现视为新事件。
func (w *Worker) resetDeadlockSignature() {
	w.deadlockSigMu.Lock()
	w.deadlockSig = ""
	w.deadlockSigMu.Unlock()
}

// permitContext 构造发令许可请求上下文并携带当前站点代次（D18：许可入口
// 按代次与站点策略校验；无代次记录的兼容部署保持为空按 observe 处理）。
// permitContext 构造携带站点当前派发代次的请求上下文（缺代次时由核心按策略判定）。
func (w *Worker) permitContext(ctx context.Context, requestID string) *rcsv1.RequestContext {
	reqCtx := &rcsv1.RequestContext{SiteId: w.cfg.SiteID, RequestId: requestID}
	if epoch, has, err := w.st.CurrentSiteEpoch(ctx, w.cfg.SiteID); err == nil && has {
		reqCtx.DispatchEpoch = &epoch
	}
	return reqCtx
}

// withWorkerEpoch 把站点当前代次注入上下文：工作者内部写路径（非 gRPC 入口）
// 同样要能做 R08 栅栏复核；读不到代次时不注入，由站点策略判定。
func (w *Worker) withWorkerEpoch(ctx context.Context) context.Context {
	epoch, has, err := w.st.CurrentSiteEpoch(ctx, w.cfg.SiteID)
	if err != nil || !has {
		return ctx
	}
	return context.WithValue(ctx, requestEpochKey{}, &epoch)
}

// ensureWorkflow 加载默认工作流脚本到 rcs-lua；失败不退出进程，后续求值自动重试。
func (w *Worker) ensureWorkflow(ctx context.Context) {
	if w.workflowLoaded {
		return
	}
	if err := w.loadWorkflow(ctx); err != nil {
		w.cfg.Logger.Warn("load workflow failed", "siteId", w.cfg.SiteID, "error", err)
	}
}

// loadWorkflow 调用 Lua 运行器加载并缓存脚本，返回固定 WorkflowRef。
func (w *Worker) loadWorkflow(ctx context.Context) error {
	ref := &rcsv1.WorkflowRef{
		WorkflowId:       w.cfg.WorkflowID,
		WorkflowRevision: w.cfg.WorkflowRevision,
		RuntimeAbi:       workerWorkflowABI,
		SourceSha256:     w.workflowDigest,
	}
	evalCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := w.cfg.Lua.LoadWorkflow(evalCtx, &rcsv1.LoadWorkflowRequest{
		Context:       &rcsv1.RequestContext{SiteId: w.cfg.SiteID, RequestId: "load-workflow"},
		Workflow:      ref,
		LuaSourceUtf8: w.cfg.WorkflowSource,
	})
	if err != nil {
		return err
	}
	if reply.GetWorkflow() != nil {
		w.workflow = reply.GetWorkflow()
	} else {
		w.workflow = ref
	}
	w.workflowLoaded = true
	return nil
}

// ---------- 调度：为待调度任务分配车辆并提交首段资源 ----------

// schedule 对站点各活跃调度域执行一轮增量调度，并把已提交放行的任务推进为
// ASSIGNED（写入车辆与首动作站点投影并产生 WMS 回传事件）。
func (w *Worker) schedule(ctx context.Context) error {
	domains, err := w.activeDomains(ctx)
	if err != nil {
		return err
	}
	for _, domainID := range domains {
		taskIDs, err := w.schedulableTaskIDs(ctx)
		if err != nil {
			return err
		}
		if len(taskIDs) == 0 {
			return nil
		}
		snap, err := w.st.BuildSnapshot(ctx, w.cfg.SiteID, taskIDs)
		if err != nil {
			return err
		}
		dr := w.sched.scheduleDomainOnSnapshot(ctx, snap, domainID, taskIDs)
		for _, dec := range dr.Tasks {
			if dec.Status != decisionGranted || dec.VehicleID == "" {
				continue
			}
			if err := w.st.AssignTaskFromGrant(ctx, w.cfg.SiteID, dec.TaskID, dec.VehicleID); err != nil {
				w.cfg.Logger.Warn("assign task failed", "taskId", dec.TaskID, "vehicleId", dec.VehicleID, "error", err)
				continue
			}
			w.cfg.Logger.Info("task assigned", "taskId", dec.TaskID, "vehicleId", dec.VehicleID,
				"domainId", domainID, "reservations", len(dec.ReservationIDs))
		}
	}
	return nil
}

// activeDomains 查询站点活跃调度域（稳定排序）。
func (w *Worker) activeDomains(ctx context.Context) ([]string, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT domain_id FROM rcs_core.scheduling_domains
		 WHERE site_id=$1 AND state='active' ORDER BY domain_id`, w.cfg.SiteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// schedulableTaskIDs 查询可调度任务：已受理/就绪、非无优先级、无车辆与预约占用，
// 并排除处于接管冻结中的任务（N04 §4.3：FORCED 工单建单即冻结整任务派发）。
//
// 排序按业务优先级与“有效等待起点”：冻结与接管期间不计等待龄期（§4.4 第 4 条），
// 因此队列时间 = created_at + 该任务已发生的 FORCED 冻结时长，避免以故障时长
// 换取插队优势。
func (w *Worker) schedulableTaskIDs(ctx context.Context) ([]string, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT t.task_id FROM rcs_core.tasks t
		 WHERE t.site_id=$1 AND t.archived_at IS NULL
		   AND t.state IN (1,3)
		   AND t.priority_class <> 4
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.vehicles v
		                   WHERE v.site_id=t.site_id AND v.assigned_task_id=t.task_id)
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.resource_reservations r
		                   WHERE r.site_id=t.site_id AND r.task_id=t.task_id
		                     AND r.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN'))
		   AND NOT EXISTS (SELECT 1 FROM rcs_core.manual_takeovers m
		                   WHERE m.site_id=t.site_id AND m.task_id=t.task_id
		                     AND m.kind='FORCED' AND m.state='PENDING'
		                     AND now() < m.created_at + ($2::int * interval '1 second'))
		 ORDER BY t.priority_class,
		          t.created_at + COALESCE((
		              SELECT sum(LEAST(
		                         CASE WHEN m.state='PENDING' THEN now()
		                              ELSE COALESCE(m.confirmed_at, m.updated_at) END,
		                         m.created_at + ($2::int * interval '1 second'))
		                     - m.created_at)
		                FROM rcs_core.manual_takeovers m
		               WHERE m.site_id=t.site_id AND m.task_id=t.task_id
		                 AND m.kind='FORCED'), interval '0'),
		          t.created_at`,
		w.cfg.SiteID, w.st.freezeTimeoutSeconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---------- 任务推进：Lua 求值、命令下发与终态收敛 ----------

// driveTasks 遍历执行中的任务（ASSIGNED/RUNNING），逐个推进工作流与命令意图。
func (w *Worker) driveTasks(ctx context.Context) error {
	rows, err := w.st.db.Query(ctx,
		`SELECT task_id, external_task_id, state FROM rcs_core.tasks
		 WHERE site_id=$1 AND archived_at IS NULL AND state IN (4,5)
		 ORDER BY created_at`, w.cfg.SiteID)
	if err != nil {
		return err
	}
	type activeTask struct {
		taskID     string
		externalID string
		state      int32
	}
	var tasks []activeTask
	for rows.Next() {
		var t activeTask
		if err := rows.Scan(&t.taskID, &t.externalID, &t.state); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, t := range tasks {
		if err := w.driveTask(ctx, t.taskID, t.externalID); err != nil {
			w.cfg.Logger.Warn("drive task failed", "taskId", t.taskID, "error", err)
		}
	}
	return nil
}

// driveTask 推进单个任务：先处理未完成命令意图，再按流程状态求值下一步。
func (w *Worker) driveTask(ctx context.Context, taskID, externalID string) error {
	vehicleID, err := w.assignedVehicle(ctx, taskID)
	if err != nil {
		return err
	}
	intents, err := w.taskIntents(ctx, taskID)
	if err != nil {
		return err
	}
	// N04 接管冻结：在途命令不取消、按原回执链自然收尾；冻结期间不新建段与命令。
	// 与 task.pause 两套机制可叠加，这里只影响“是否继续求值下一步”。
	takeoverFrozen, err := w.st.TaskFreezeActive(ctx, w.cfg.SiteID, taskID)
	if err != nil {
		return err
	}
	var active, failed, frozen *workerIntent
	for i := range intents {
		it := &intents[i]
		switch it.resultState {
		case "", cmdAttempted:
			// 尚未下发或已下发待设备证据：保持当前步骤，不推进后续动作。
			if active == nil {
				active = it
			}
		case cmdFailed, cmdRejected:
			failed = it
		case cmdUnknown:
			// 结果不明保持保护，等待对账流程处理，不推进后续步骤。
			return nil
		case cmdFrozen:
			// 许可失败冻结：任务保持 RUNNING，不推进后续步骤；到复核时点做一次受控重派。
			if frozen == nil {
				frozen = it
			}
		}
	}
	if failed != nil {
		reason := "步骤 " + failed.stepKey + " 执行失败"
		return w.st.CompleteTaskExecution(ctx, w.cfg.SiteID, taskID, false, reason)
	}
	// D：任务级停摆看门狗。活动/冻结意图长时间既无新发送尝试也无新证据时写
	// TASK_STALLED 台账并告警（只做可观测，不自动恢复），覆盖“任务永久 RUNNING
	// 且没有任何运维信号”的盲区（编译阻断型错误曾整体绕过许可阶梯）。
	if it := firstWorkerIntent(active, frozen); it != nil && !takeoverFrozen {
		if err := w.watchTaskStall(ctx, taskID, it); err != nil {
			return err
		}
	}
	if active != nil {
		return w.driveIntent(ctx, taskID, vehicleID, active, false, takeoverFrozen)
	}
	if frozen != nil {
		return w.probeFrozenIntent(ctx, taskID, vehicleID, frozen, takeoverFrozen)
	}
	// D23：段边界暂停——无在途动作即边界，先把待决暂停落为 PAUSED，再决定是否继续
	// 求值下一步（暂停期间不下发新动作，开关关闭时本调用恒为 no-op）。
	if paused, err := w.st.ApplyPauseBoundaryIfPending(ctx, w.cfg.SiteID, taskID); err != nil {
		return err
	} else if paused {
		return nil
	}
	if takeoverFrozen {
		// §4.3 第 1 条：冻结期间新段、续段意图恒为 0（工单确认/超时解冻后自动恢复求值）。
		return nil
	}
	return w.evaluateWorkflow(ctx, taskID, externalID, vehicleID)
}

// probeFrozenIntent 是冻结意图的解冻出口：冻结不是单向门。许可中断恢复或会话重建后，
// 到达复核时点（退避上限，缺省 30s）就解冻一次并按正常路径重新复核许可——复核成功
// 即恢复正常派发（新尝试处置为 attempted，连续失败段自然清零）；仍失败则下一轮重新
// 冻结（台账按 dedup 窗口限频），任务始终 RUNNING。
func (w *Worker) probeFrozenIntent(ctx context.Context, taskID, vehicleID string,
	it *workerIntent, takeoverFrozen bool) error {
	deviceID := it.deviceID
	if deviceID == "" {
		deviceID = vehicleID
	}
	lastAt, _, err := w.lastAttempt(ctx, deviceID, it.commandID)
	if err != nil {
		return err
	}
	// 复核周期取“预算用尽后的下一档退避”（缺省 8 次时即上限 30s），避免解冻探测本身
	// 变成高频重派。
	if !lastAt.IsZero() && time.Since(lastAt) < permitUnfreezeInterval(w.cfg) {
		return nil
	}
	changed, err := w.st.UnfreezeIntentResult(ctx, w.cfg.SiteID, taskID, it.intentID)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	w.cfg.Logger.Warn("permit frozen intent reprobe after recovery window",
		"taskId", taskID, "deviceId", deviceID, "commandId", it.commandID,
		"stepKey", it.stepKey)
	thawed := *it
	thawed.resultState = ""
	return w.driveIntent(ctx, taskID, vehicleID, &thawed, true, takeoverFrozen)
}

// permitUnfreezeInterval 返回冻结意图的复核周期：预算用尽后的下一档退避（上限 30s）。
func permitUnfreezeInterval(cfg WorkerConfig) time.Duration {
	return permitResendBackoff(cfg.ResendAfter, cfg.ResendBudget)
}

const (
	// taskStallReason 是任务级停摆台账/告警的原因码（只做可观测，不自动恢复）。
	taskStallReason = "TASK_STALLED"
)

// taskStallWindow 返回任务停摆判定窗口：max(2×冻结复核周期, 段末停摆阈值)。
// 取两者较大值，避免正常的退避/复核周期被误判为停摆。
func taskStallWindow(cfg WorkerConfig) time.Duration {
	window := 2 * permitUnfreezeInterval(cfg)
	if cfg.SegmentStallTimeout > window {
		window = cfg.SegmentStallTimeout
	}
	return window
}

// watchTaskStall 是任务级停摆看门狗：活动/冻结意图在停摆窗口内既无新发送尝试
// 也无新证据时，写一条 TASK_STALLED 台账 + WARN 告警（按契约台账限频）。
//
// 只做可见性，不自动恢复：停摆原因可能是许可故障、证据缺失或编译阻断，
// 自动动作必须由既有恢复链（许可阶梯冻结/复核、段末停摆恢复）决定。
func (w *Worker) watchTaskStall(ctx context.Context, taskID string, it *workerIntent) error {
	if it == nil || it.commandID == "" {
		return nil
	}
	progressAt, err := w.st.TaskLastProgress(ctx, w.cfg.SiteID, taskID)
	if err != nil || progressAt.IsZero() {
		return err
	}
	idle := time.Since(progressAt)
	window := taskStallWindow(w.cfg)
	if idle < window {
		return nil
	}
	if !w.contractLedgerAllowed(OrderContractObserve, taskID, "task-stalled:"+it.commandID) {
		return nil
	}
	w.st.recordTaskStallEvent(ctx, w.cfg.SiteID, taskID, it.commandID, it.stepKey, idle)
	w.cfg.Logger.Warn("TASK_STALLED: 任务长时间无进展（无新发送尝试/无新证据）",
		"taskId", taskID, "stepKey", it.stepKey, "commandId", it.commandID,
		"idleSeconds", int(idle.Seconds()), "windowSeconds", int(window.Seconds()),
		"reason", taskStallReason)
	return nil
}

// firstWorkerIntent 返回第一个非空意图（活动优先于冻结）。
func firstWorkerIntent(intents ...*workerIntent) *workerIntent {
	for _, it := range intents {
		if it != nil {
			return it
		}
	}
	return nil
}

// assignedVehicle 查询任务当前绑定的车辆（车辆唯一分配是我们权威）。
func (w *Worker) assignedVehicle(ctx context.Context, taskID string) (string, error) {
	var vehicleID string
	err := w.st.db.QueryRow(ctx,
		`SELECT vehicle_id FROM rcs_core.vehicles
		 WHERE site_id=$1 AND assigned_task_id=$2 LIMIT 1`, w.cfg.SiteID, taskID).Scan(&vehicleID)
	if err == store.ErrNoRows {
		return "", status.Errorf(codes.FailedPrecondition, "VEHICLE_NOT_ASSIGNED: 任务 %s 无绑定车辆", taskID)
	}
	return vehicleID, err
}

// workerIntent 是命令意图的工作者视图。
type workerIntent struct {
	intentID    string
	stepKey     string
	iteration   uint32
	actionType  string
	targetRes   string
	parameters  []byte
	state       string
	commandID   string
	deviceID    string
	sessionGen  uint64
	resultState string
}

// taskIntents 按提交顺序读取任务命令意图（含结果状态）。
func (w *Worker) taskIntents(ctx context.Context, taskID string) ([]workerIntent, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT intent_id, step_key, iteration, action_type, target_resource_id, parameters,
		        state, command_id, device_id, session_generation, result_state
		 FROM rcs_core.command_intents
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY committed_at, intent_id`, w.cfg.SiteID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workerIntent
	for rows.Next() {
		var it workerIntent
		var commandID, deviceID, resultState *string
		var sessionGen *int64
		if err := rows.Scan(&it.intentID, &it.stepKey, &it.iteration, &it.actionType,
			&it.targetRes, &it.parameters, &it.state, &commandID, &deviceID,
			&sessionGen, &resultState); err != nil {
			return nil, err
		}
		if commandID != nil {
			it.commandID = *commandID
		}
		if deviceID != nil {
			it.deviceID = *deviceID
		}
		if sessionGen != nil {
			it.sessionGen = uint64(*sessionGen)
		}
		if resultState != nil {
			it.resultState = *resultState
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// driveIntent 推进单条命令意图：本地步骤直接完成；设备步骤登记尝试、
// 复核许可后下发适配器；已有命令则按查询证据判断是否需要重发。
func (w *Worker) driveIntent(ctx context.Context, taskID, vehicleID string, it *workerIntent,
	probe bool, takeoverFrozen bool) error {
	switch it.actionType {
	case "task.wait":
		// 等待步骤不产生设备动作，作为流程屏障本地完成。
		return w.st.setIntentResultLocal(ctx, w.cfg.SiteID, taskID, it.intentID, cmdSucceeded)
	case "task.unsupported":
		// 未支持的任务动作明确失败，不空转阻塞任务。
		return w.st.setIntentResultLocal(ctx, w.cfg.SiteID, taskID, it.intentID, cmdRejected)
	}
	isRobot := strings.HasPrefix(it.actionType, "robot.")
	deviceID := it.targetRes
	deviceAction := it.actionType
	if isRobot {
		deviceID = vehicleID
		deviceAction = strings.TrimPrefix(it.actionType, "robot.")
	}
	if deviceID == "" {
		return w.st.setIntentResultLocal(ctx, w.cfg.SiteID, taskID, it.intentID, cmdRejected)
	}
	// 机器人意图在本轮只取一次车辆位置快照，段末判定与订单编译共用它：
	// 两处各自读一次时，车辆恰好在本轮走到段末会让判定读到起点、编单读到段末，
	// 同一订单键被编译成不同内容，撞 SEGMENT_AUTHORIZATION_IMMUTABLE。
	var startNode string
	var startPose *rcsv1.Pose
	if isRobot {
		var perr error
		startNode, startPose, perr = w.vehiclePosition(ctx, deviceID)
		if perr != nil {
			return perr
		}
	}
	// N04 §4.3 第 1 条：接管冻结期间不新建命令，也不为未外发意图推进任务执行态。
	// 只拦 commandID 为空的意图；已有命令的在途收尾与重发仍按原回执链处理。
	if it.commandID == "" && takeoverFrozen {
		w.cfg.Logger.Debug("dispatch held by takeover freeze",
			"taskId", taskID, "stepKey", it.stepKey, "actionType", it.actionType)
		return nil
	}
	// 任务进入执行态并投影当前 WMS 动作（load/unload），仅在状态变化时写事件。
	wmsState := wmsStateForStep(it.stepKey, it.actionType)
	if err := w.st.MarkTaskRunning(ctx, w.cfg.SiteID, taskID, wmsState); err != nil {
		return err
	}
	// D+A/Q-08：段末推进必须先于下一段订单绑定，否则下一段授权行的 created_at
	// 会早于本段的 confirmed_at（证据链倒序）。已有命令且段末证据已到时先推进本段。
	if isRobot && it.commandID != "" {
		advanced, aerr := w.advancePartialSegment(ctx, taskID, deviceID, it)
		if aerr != nil {
			return aerr
		}
		if advanced {
			return nil
		}
	}
	if isRobot && it.commandID != "" {
		atEnd, eer := w.segmentEndReached(ctx, taskID, it, startNode, startPose)
		if eer != nil {
			return eer
		}
		if atEnd {
			// 车辆已到本段段末：重编译必然改变内容并撞不可变护栏；直接进入
			// 证据核对与停摆恢复，reconcile 在无订单时也不会重发。
			return w.reconcilePendingIntent(ctx, taskID, deviceID, deviceAction,
				isRobot, it, nil, 0, probe)
		}
	}
	// C：许可阶梯门禁前移。订单编译可能因段授权不可用/证据不可变等结构性原因失败
	// （SEGMENT_UNAVAILABLE、SEGMENT_AUTHORIZATION_IMMUTABLE 等），此前这些错误在
	// permitRetryGate 之前直接返回：没有新发送尝试 ⇒ 连续失败段不再增长 ⇒ 退避与
	// 预算冻结永不触发，任务静默停在 RUNNING。这里对已下发命令先过许可闸，
	// 使“编译阻断型错误”也受同一退避/冻结/复核约束（streak=0 时是 no-op）。
	if it.commandID != "" {
		if skip, gerr := w.permitRetryGate(ctx, taskID, deviceID, it, it.commandID, probe); gerr != nil {
			return gerr
		} else if skip {
			return nil
		}
	}
	// 机器人步骤生成类型化订单（序号、释放边界与业务阶段），外设步骤沿用设备动作。
	var orderPlan *robotOrderPlan
	if isRobot && w.supportsTypedOrder(ctx, deviceID) {
		params, err := decodeParams(it.parameters)
		if err != nil {
			return err
		}
		orderPlan, err = w.robotOrderForIntent(ctx, taskID, vehicleID, it,
			deviceAction, params.AsMap(), startNode, startPose)
		if err != nil {
			// D+A：下一段授权暂不可得（容量/保护/状态）不是失败：保持 RUNNING、
			// 限频告警、不重发，等条件恢复后由下一轮重新申请。
			if isSegmentHoldError(err) {
				if w.contractLedgerAllowed(OrderContractObserve, taskID, "segment-wait:"+it.commandID) {
					w.cfg.Logger.Warn("next segment authorization unavailable; keep RUNNING",
						"taskId", taskID, "vehicleId", vehicleID, "stepKey", it.stepKey,
						"reason", orderErrSegmentHold, "error", err.Error())
				}
				return nil
			}
			return err
		}
		// 同一命令永不更换订单键：已下发命令的编单键必须与本命令最近一次发送尝试登记的
		// 订单键一致。意图快照（driveTask 本轮读到的 result_state）可能落后于并发的执行
		// 证据落库——证据已确认本段、快照仍是 attempted 时，段序号会被 +1 编出下一段的
		// 键；若沿用在途 command_id 落库，该行永远不会外发（reconcile 见 disposition 已
		// 终态直接返回），成为停在 planned 的幽灵段。续段只能由段末推进新建意图（新
		// command_id + 新订单键）产生，所以这里丢弃本轮编译结果，交回 reconcile 等证据。
		if orderPlan != nil && it.commandID != "" {
			inflightKey, kerr := w.st.LatestAttemptOrderKey(ctx, w.cfg.SiteID, deviceID, it.commandID)
			if kerr != nil {
				return kerr
			}
			if inflightKey != "" && inflightKey != orderPlan.Segment.OrderKey {
				// 正式告警：出现即说明意图快照落后于执行证据，是幽灵段的直接前兆。
				w.cfg.Logger.Warn("INFLIGHT_ORDER_KEY_SWITCH",
					"taskId", taskID, "vehicleId", vehicleID, "deviceId", deviceID,
					"stepKey", it.stepKey, "intentId", it.intentID, "commandId", it.commandID,
					"intentResult", it.resultState, "inflightKey", inflightKey,
					"newKey", orderPlan.Segment.OrderKey,
					"from", orderPlan.Segment.FromNode, "to", orderPlan.Segment.ToNode,
					"partial", orderPlan.Segment.Partial, "seq", orderPlan.Segment.Seq)
				return w.reconcilePendingIntent(ctx, taskID, deviceID, deviceAction,
					isRobot, it, nil, 0, probe)
			}
		}
		// R04：授权段与目标位姿随订单键持久化，订单外发前先落绑定（可核对、可对账）。
		if orderPlan != nil {
			taskVersion, verr := w.currentTaskVersion(ctx, taskID)
			if verr != nil {
				taskVersion = 0
			}
			if err := w.st.RecordOrderAuthorization(ctx, w.cfg.SiteID,
				orderPlan.Order.GetRobotOrderKey(), taskID, "cmd-"+it.intentID,
				int64(taskVersion), orderPlan.Order, orderPlan.PoseSource,
				orderPlan.Segment); err != nil {
				return err
			}
		}
	}
	var order *rcsv1.RobotOrder
	var planned int
	if orderPlan != nil {
		order = orderPlan.Order
		planned = orderPlan.Planned
	}
	if it.commandID == "" {
		return w.dispatchNewIntent(ctx, taskID, vehicleID, deviceID, deviceAction,
			isRobot, it, order, planned, probe)
	}
	return w.reconcilePendingIntent(ctx, taskID, deviceID, deviceAction,
		isRobot, it, order, planned, probe)
}

// dispatchNewIntent 首次下发命令意图：读取会话代次、登记发送尝试、复核许可后外发。
// 机器人订单携带订单键/更新号/计划尾序号，协议引用与发送尝试同事务持久化。
func (w *Worker) dispatchNewIntent(ctx context.Context, taskID, vehicleID, deviceID,
	deviceAction string, isRobot bool, it *workerIntent, order *rcsv1.RobotOrder,
	planned int, probe bool) error {
	if isRobot && w.cfg.Robot == nil {
		return status.Error(codes.FailedPrecondition, "ROBOT_ADAPTER_UNAVAILABLE: 未配置机器人适配器")
	}
	if !isRobot && w.cfg.Periph == nil {
		return status.Error(codes.FailedPrecondition, "PERIPH_ADAPTER_UNAVAILABLE: 未配置外设适配器")
	}
	session, err := w.st.GetDeviceSession(ctx, w.cfg.SiteID, deviceID)
	if err != nil {
		return err
	}
	if session.GetSessionGeneration() == 0 {
		return nil // 设备尚未登记会话，等待适配器上线后重试。
	}
	controlVer, err := w.deviceControlVersion(ctx, deviceID)
	if err != nil {
		return err
	}
	commandID := "cmd-" + it.intentID
	// 许可不可达退避：登录发送尝试之前先按同一命令的连续失败段退避，避免每 tick
	// 用新的尝试号重派（命令 ID 稳定，不因失败换键）。
	if skip, gerr := w.permitRetryGate(ctx, taskID, deviceID, it, commandID, probe); gerr != nil {
		return gerr
	} else if skip {
		return nil
	}
	attemptNo, err := w.nextAttemptNo(ctx, deviceID, commandID)
	if err != nil {
		return err
	}
	protocolRef := protocolRefFor(it, commandID, isRobot, order, planned, "")
	expiresAt := time.Now().UTC().Add(w.cfg.CommandTTL)
	if _, err := w.st.RegisterSendAttempt(ctx, &SendAttemptInput{
		SiteID: w.cfg.SiteID, DeviceID: deviceID,
		SessionGeneration: session.GetSessionGeneration(),
		CommandID:         commandID, AttemptNo: attemptNo,
		TaskID: taskID, StepKey: it.stepKey, StepIteration: it.iteration,
		ProtocolRef: protocolRef, ExpiresAt: &expiresAt,
		DispatchEpoch: w.permitContext(ctx, "attempt-"+commandID).DispatchEpoch,
	}); err != nil {
		return err
	}
	if _, err := w.st.CheckCommandPermit(ctx, w.cfg.SiteID, &rcsv1.CheckCommandPermitRequest{
		Context:              w.permitContext(ctx, "permit-"+commandID),
		Target:               &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: session.GetSessionGeneration()},
		CommandId:            commandID,
		AttemptNo:            attemptNo,
		DeviceControlVersion: controlVer,
	}); err != nil {
		w.handlePermitRejection(ctx, taskID, it, deviceID, err)
		return err
	}
	return w.sendDeviceCommand(ctx, deviceID, commandID, attemptNo, controlVer,
		session.GetSessionGeneration(), taskID, it, deviceAction, isRobot, expiresAt,
		order, planned)
}

// protocolRefFor 构造本尝试的协议引用：机器人订单记录订单键、更新号、计划尾
// 序号与期望终点序号（R02 成功判定基准），外设记录请求 ID。
func protocolRefFor(it *workerIntent, commandID string, isRobot bool,
	order *rcsv1.RobotOrder, planned int, protocolVersion string) *rcsv1.ProtocolCommandRef {
	ref := &rcsv1.ProtocolCommandRef{}
	if isRobot && order != nil {
		// 记录本次下发所用协议版本：跨协议重发时据此判定旧去重结论不可复用。
		ref.ProtocolVersion = protocolVersion
		ref.OrderId = order.GetRobotOrderKey()
		updateIndex := order.GetUpdateIndex()
		ref.OrderUpdateId = &updateIndex
		if order.StartSequence != nil {
			seq := uint32(planned)
			ref.LastSequenceId = &seq
		}
		// 期望终点序号：车端 lastNodeSequenceId 未达此值不得判定订单成功。
		expected := uint32(planned)
		ref.ExpectedLastNodeSequenceId = &expected
		return ref
	}
	if isRobot {
		ref.ActionId = commandID
		return ref
	}
	ref.ProtocolVersion = "periph.sim"
	ref.PeripheralRequestId = commandID
	return ref
}

// advancePartialSegment 在段订单执行完成后推进续段（D+A）：本段标记 confirmed、
// 创建同一 WMS 步骤的续段意图、本段意图按“段成功”收敛，任务保持 RUNNING。
//
// 返回 advanced=true 表示本次调用完成了段推进；false 表示不是段订单或段末证据
// 尚未落库（调用方继续原有核对/重发判断）。三个写入在同一个事务内完成，且顺序
// 固定为“确认本段 → 建续段 → 置本段成功”，失败不会留下旧命令已成功而续段未建
// 的中间态；重复调用幂等（段确认与续段意图都按原型判重）。
func (w *Worker) advancePartialSegment(ctx context.Context, taskID, deviceID string,
	it *workerIntent) (bool, error) {
	if it == nil {
		return false, nil
	}
	return w.st.AdvanceOrderSegment(ctx, w.cfg.SiteID, deviceID, taskID, it)
}

// reconcilePendingIntent 恢复已有命令的意图：查询适配器证据，终态证据按
// （尝试，终态结果）幂等落库；结果不明且超过重发宽限期时复用同一 commandId
// 递增尝试号重发（现场按协议去重不重复动作）。
func (w *Worker) reconcilePendingIntent(ctx context.Context, taskID, deviceID string,
	deviceAction string, isRobot bool, it *workerIntent, order *rcsv1.RobotOrder,
	planned int, probe bool) error {
	if isRobot && w.cfg.Robot == nil || !isRobot && w.cfg.Periph == nil {
		return nil
	}
	session, err := w.st.GetDeviceSession(ctx, w.cfg.SiteID, deviceID)
	if err != nil {
		return err
	}
	if session.GetSessionGeneration() == 0 {
		return nil
	}
	// D+A 停摆恢复：车辆已到段末但适配器长期无终态证据时，按新键重派续段。
	if isRobot {
		if recovered, rerr := w.recoverStalledSegment(ctx, taskID, deviceID, it); rerr != nil || recovered {
			return rerr
		}
	}
	// D+A：控制事件已把段订单判为“已执行”时，段末推进不依赖查询证据
	// （适配器查询只返回运行中也不会卡住续段）；推进失败/未命中则继续原有核对。
	if isRobot {
		if advanced, aerr := w.advancePartialSegment(ctx, taskID, deviceID, it); aerr != nil || advanced {
			return aerr
		}
	}
	// 查询适配器执行证据：终态在本函数落库（序号补推/回退），运行中等待可靠事件。
	adapterUnknown := false
	evidence, err := w.queryExecution(ctx, isRobot, deviceID, session.GetSessionGeneration(), it.commandID)
	if err != nil {
		if status.Code(err) != codes.NotFound && status.Code(err) != codes.FailedPrecondition {
			return err
		}
		// 适配器不认识该命令（重启/换实例）：结果未知，保持原关联但在宽限期后
		// 按原命令恢复；适配器侧以车辆状态做现场幂等，不重复执行物理动作。
		adapterUnknown = status.Code(err) == codes.NotFound
		evidence = nil
	} else if evidence != nil && (isExecutedState(evidence.GetState()) ||
		isNotExecutedState(evidence.GetState())) {
		// R04/ACC-R04-00：段末执行证据只代表“本段已执行”。多跳时到段末后申请
		// 下一段授权（D+A）：本段确认、续段意图新建，任务保持 RUNNING，业务动作
		// 仍挂在真正到达任务站点的最后一段（不把段成功判成任务成功）。
		if err := w.st.ApplyQueryEvidence(ctx, w.cfg.SiteID, deviceID, evidence); err != nil {
			return err
		}
		if isExecutedState(evidence.GetState()) {
			if advanced, aerr := w.advancePartialSegment(ctx, taskID, deviceID, it); aerr != nil || advanced {
				return aerr
			}
			// 末段（非段订单）执行完成后同样要确认本段：否则订单授权行永远停在
			// planned，证据链缺少“段已确认”的终点。
			key, kerr := w.st.LatestAttemptOrderKey(ctx, w.cfg.SiteID, deviceID, it.commandID)
			if kerr != nil {
				return kerr
			}
			if key != "" {
				if cerr := w.st.ConfirmOrderSegment(ctx, w.cfg.SiteID, key); cerr != nil {
					return cerr
				}
			}
		}
		return nil
	} else if evidence != nil && evidence.GetState() != rcsv1.ExecutionState_EXECUTION_UNKNOWN &&
		evidence.GetState() != rcsv1.ExecutionState_EXECUTION_STATE_UNSPECIFIED {
		// 适配器已受理或执行中：保持原关联，等待可靠控制事件推进结果。
		return nil
	}
	// 已回 ATTEMPTED 的命令已被车端受理，不再重发（避免消耗未确认序号）；
	// 适配器明确不认识命令时例外，按原命令恢复。
	disposition, err := w.st.LatestAttemptDisposition(ctx, w.cfg.SiteID, deviceID, it.commandID)
	if err != nil {
		return err
	}
	switch trimDisposition(disposition) {
	case attemptAttempted:
		if !adapterUnknown {
			return nil
		}
	case attemptSucceeded, attemptFailed, attemptCanceled, attemptNotExecuted:
		return nil
	}
	lastAt, attemptNo, err := w.lastAttempt(ctx, deviceID, it.commandID)
	if err != nil {
		return err
	}
	if !lastAt.IsZero() && time.Since(lastAt) < w.cfg.ResendAfter {
		return nil
	}
	// 许可失败退避：适配器发送前拒绝/许可复核中断时按指数退避，预算用尽冻结对账。
	if skip, gerr := w.permitRetryGate(ctx, taskID, deviceID, it, it.commandID, probe); gerr != nil {
		return gerr
	} else if skip {
		return nil
	}
	// R05+D+A：在途订单若登记为历史占位位姿（pose_source=placeholder），说明该单
	// 没有地图几何：冻结对账、不重发，等人工/对账处理后按新几何重新编单。
	inflightKey := ""
	if order != nil {
		inflightKey = order.GetRobotOrderKey()
	}
	if inflightKey == "" {
		var kerr error
		inflightKey, kerr = w.st.LatestAttemptOrderKey(ctx, w.cfg.SiteID, deviceID, it.commandID)
		if kerr != nil {
			return kerr
		}
	}
	if isRobot && inflightKey != "" {
		poseSource, perr := w.st.OrderAuthorizationPoseSource(ctx, w.cfg.SiteID, inflightKey)
		if perr != nil {
			return perr
		}
		if poseSource == segmentPoseSourceLegacy {
			return w.freezeLegacyGeometry(ctx, taskID, it, deviceID, deviceAction)
		}
	}
	if isRobot && order == nil {
		// 段末等待/停摆恢复路径没有可重发载荷：等待证据或恢复，不重发未知命令。
		return nil
	}
	// R05：结果未知时按车型去重能力分流。只有“结果可查 + 可去重”同时成立才允许
	// 按原命令 ID 重发；否则冻结对账（不重发、不推进序号），避免重复物理动作。
	// 不重发是安全底线，两种契约模式下都不下调；站点开关只决定是否登记冻结结果
	// 并转入对账（enforce）还是仅记录判定（observe）。
	currentProtocol := ""
	if adapterUnknown {
		// 能力表按车辆动作类型登记（核心业务动作 load/unload 需先映射到车型动作）。
		protocolHint := ""
		if isRobot {
			hint, herr := w.st.LatestAttemptProtocolVersion(ctx, w.cfg.SiteID, deviceID, it.commandID)
			if herr != nil {
				return herr
			}
			protocolHint = hint
		}
		query, dedup, proto := w.deviceDedupCapability(ctx, isRobot, deviceID,
			nodeActionTypeFor(deviceAction), protocolHint)
		currentProtocol = proto
		if !query || !dedup {
			// 两种模式都冻结对账（不重发）；台账记录本应冻结或实际冻结。
			return w.freezeUnknownResult(ctx, taskID, it, deviceID, deviceAction, isRobot)
		}
	}
	controlVer, err := w.deviceControlVersion(ctx, deviceID)
	if err != nil {
		return err
	}
	expiresAt := time.Now().UTC().Add(w.cfg.CommandTTL)
	protocolRef := protocolRefFor(it, it.commandID, isRobot, order, planned, currentProtocol)
	if attemptNo == 0 {
		attemptNo = 1
	}
	if _, err := w.st.RegisterSendAttempt(ctx, &SendAttemptInput{
		SiteID: w.cfg.SiteID, DeviceID: deviceID,
		SessionGeneration: session.GetSessionGeneration(),
		CommandID:         it.commandID, AttemptNo: attemptNo + 1,
		TaskID: taskID, StepKey: it.stepKey, StepIteration: it.iteration,
		ProtocolRef: protocolRef, ExpiresAt: &expiresAt,
		DispatchEpoch: w.permitContext(ctx, "attempt-"+it.commandID).DispatchEpoch,
	}); err != nil {
		return err
	}
	if _, err := w.st.CheckCommandPermit(ctx, w.cfg.SiteID, &rcsv1.CheckCommandPermitRequest{
		Context:              w.permitContext(ctx, "permit-"+it.commandID),
		Target:               &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: session.GetSessionGeneration()},
		CommandId:            it.commandID,
		AttemptNo:            attemptNo + 1,
		DeviceControlVersion: controlVer,
	}); err != nil {
		w.handlePermitRejection(ctx, taskID, it, deviceID, err)
		return err
	}
	return w.sendDeviceCommand(ctx, deviceID, it.commandID, attemptNo+1, controlVer,
		session.GetSessionGeneration(), taskID, it, deviceAction, isRobot, expiresAt,
		order, planned)
}

// handlePermitRejection 对永久性许可拒绝记录命令结果拒绝，避免持续空转重试；
// 会话/命令登记类暂时性错误留待下一轮重新核对。
func (w *Worker) handlePermitRejection(ctx context.Context, taskID string, it *workerIntent,
	deviceID string, err error) {
	if status.Code(err) != codes.FailedPrecondition {
		return
	}
	msg := err.Error()
	for _, retryable := range []string{"STALE_SESSION", "COMMAND_NOT_FOUND"} {
		if strings.Contains(msg, retryable) {
			return
		}
	}
	w.cfg.Logger.Warn("command permit rejected", "taskId", taskID, "deviceId", deviceID,
		"commandId", it.commandID, "reason", msg)
	_ = w.st.setIntentResultLocal(ctx, w.cfg.SiteID, taskID, it.intentID, cmdRejected)
}

// sendDeviceCommand 构造设备载荷并调用适配器 SendCommand：机器人步骤下发
// 类型化订单，外设步骤下发设备动作；回执处置同事务写发送尝试与订单序号状态。
func (w *Worker) sendDeviceCommand(ctx context.Context, deviceID, commandID string, attemptNo uint32,
	controlVer, sessionGen uint64, taskID string, it *workerIntent, deviceAction string,
	isRobot bool, expiresAt time.Time, order *rcsv1.RobotOrder, planned int) error {
	params, err := decodeParams(it.parameters)
	if err != nil {
		return err
	}
	payload := &rcsv1.DeviceAction{ActionType: deviceAction, Parameters: params}
	if isRobot {
		payload.ParameterSchemaId = "rcs.robot.action.v1"
	} else {
		payload.ParameterSchemaId = "rcs." + it.actionType + ".v1"
	}
	req := &rcsv1.SendCommandRequest{
		// R06/R08：许可上下文一次构造并透传，dispatchEpoch 不得在适配器侧丢失
		// （适配器会用同一上下文回核 CheckCommandPermit，enforce 下缺失即被拒）。
		Context:              w.permitContext(ctx, commandID),
		Target:               &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: sessionGen},
		CommandId:            commandID,
		AttemptNo:            attemptNo,
		TaskId:               taskID,
		StepId:               it.stepKey,
		DeviceControlVersion: controlVer,
		ExpiresAt:            timestamppb.New(expiresAt),
	}
	switch {
	case isRobot && order != nil:
		req.Payload = &rcsv1.SendCommandRequest_RobotOrder{RobotOrder: order}
	case isRobot:
		req.Payload = &rcsv1.SendCommandRequest_RobotAction{RobotAction: payload}
	default:
		req.Payload = &rcsv1.SendCommandRequest_PeripheralAction{PeripheralAction: payload}
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var reply *rcsv1.SendCommandReply
	if isRobot {
		reply, err = w.cfg.Robot.SendCommand(callCtx, req)
	} else {
		reply, err = w.cfg.Periph.SendCommand(callCtx, req)
	}
	if err != nil {
		return err
	}
	// 回执处置与序号状态同事务落库：ATTEMPTED 推进 confirmed，RESULT_UNKNOWN
	// 只写 planned，REJECTED_BEFORE_SEND 不消耗序号（R1）。
	if err := w.st.RecordSendOutcome(ctx, &SendOutcomeInput{
		SiteID: w.cfg.SiteID, DeviceID: deviceID, CommandID: commandID,
		AttemptNo: attemptNo, Disposition: reply.GetDisposition(),
		RobotOrderKey: order.GetRobotOrderKey(), PlannedSeq: planned,
		UpdateIndex: int(order.GetUpdateIndex()),
	}); err != nil {
		return err
	}
	switch reply.GetDisposition() {
	case rcsv1.SendCommandReply_ATTEMPTED, rcsv1.SendCommandReply_RESULT_UNKNOWN:
		return nil
	default:
		// 适配器发送前拒绝（含许可不可达/许可窗口缺失）：核心侧记 order_contract/rejected
		// 台账，按（模式, 任务, 命令）dedup 窗口限频，供审计定位拒绝码与调用时间。
		reason := reply.GetReason().GetCode()
		if reason == "" {
			reason = "ADAPTER_REJECTED_BEFORE_SEND"
		}
		if w.contractLedgerAllowed(w.cfg.OrderContractMode, taskID,
			"adapter-reject:"+commandID) {
			w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, commandID,
				w.cfg.OrderContractMode, "rejected", reason)
		}
		return status.Errorf(codes.FailedPrecondition,
			"COMMAND_REJECTED: 设备 %s 拒绝发送尝试 %d（%s）",
			deviceID, attemptNo, reply.GetReason().GetMessage())
	}
}

// queryExecution 查询适配器命令执行证据：机器人载荷走 RobotAdapter，外设载荷走
// PeripheralAdapter（适配器按命令 ID 返回当前推断状态）。
func (w *Worker) queryExecution(ctx context.Context, isRobot bool, deviceID string,
	sessionGen uint64, commandID string) (*rcsv1.ExecutionEvidence, error) {
	req := &rcsv1.QueryExecutionRequest{
		Context:   &rcsv1.RequestContext{SiteId: w.cfg.SiteID, RequestId: "query-" + commandID},
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: sessionGen},
		CommandId: commandID,
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var reply *rcsv1.QueryExecutionReply
	var err error
	if isRobot {
		if w.cfg.Robot == nil {
			return nil, status.Error(codes.FailedPrecondition, "ROBOT_ADAPTER_UNAVAILABLE")
		}
		reply, err = w.cfg.Robot.QueryExecution(callCtx, req)
	} else {
		if w.cfg.Periph == nil {
			return nil, status.Error(codes.FailedPrecondition, "PERIPH_ADAPTER_UNAVAILABLE")
		}
		reply, err = w.cfg.Periph.QueryExecution(callCtx, req)
	}
	if err != nil {
		return nil, err
	}
	return reply.GetEvidence(), nil
}

// ---------- 工作流求值 ----------

// evaluateWorkflow 从持久化检查点求值下一步意图并事务提交，推进任务终态。
func (w *Worker) evaluateWorkflow(ctx context.Context, taskID, externalID, vehicleID string) error {
	if !w.workflowLoaded {
		if err := w.loadWorkflow(ctx); err != nil {
			return err
		}
	}
	state, err := w.st.GetWorkflowState(ctx, w.cfg.SiteID, taskID)
	var cpVersion uint64
	checkpoint := &structpb.Struct{}
	var confirmed []*rcsv1.WorkflowEvent
	workflowRef := w.workflow
	taskVersion, verr := w.currentTaskVersion(ctx, taskID)
	if verr != nil {
		return verr
	}
	switch {
	case err == nil:
		cpVersion = state.CheckpointVersion
		if state.Checkpoint != nil {
			checkpoint = state.Checkpoint
		}
		confirmed = state.ConfirmedEvents
		if state.Workflow != nil && state.Workflow.GetWorkflowId() != "" {
			workflowRef = state.Workflow
		}
		taskVersion = state.TaskVersion
	case status.Code(err) == codes.NotFound:
		// 首次求值：检查点从空开始。
	default:
		return err
	}
	// 等待事件：未到期保持等待；到期后以定时事件驱动下一次求值。
	if state != nil && state.Wait != nil {
		if state.Wait.GetWaitUntil() != nil && state.Wait.GetWaitUntil().AsTime().After(time.Now()) {
			return nil
		}
		confirmed = append(confirmed, &rcsv1.WorkflowEvent{
			EventId:   fmt.Sprintf("timer-%s-%d", taskID, cpVersion),
			EventType: state.Wait.GetEventType(), SubjectId: state.Wait.GetSubjectId(),
			Payload: &structpb.Struct{},
		})
	}
	inputs, err := w.workflowInputs(ctx, taskID, externalID, vehicleID)
	if err != nil {
		return err
	}
	evaluationID := fmt.Sprintf("eval-%s-%d", taskID, cpVersion)
	evalCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req := &rcsv1.EvaluateNextStepRequest{
		Context:           &rcsv1.RequestContext{SiteId: w.cfg.SiteID, RequestId: evaluationID},
		Workflow:          workflowRef,
		TaskId:            taskID,
		TaskVersion:       taskVersion,
		CheckpointVersion: cpVersion,
		EvaluationId:      evaluationID,
		Inputs:            inputs,
		Checkpoint:        checkpoint,
		ConfirmedEvents:   confirmed,
		BudgetMs:          500,
		ReplaySeed:        1,
	}
	reply, err := w.cfg.Lua.EvaluateNextStep(evalCtx, req)
	if status.Code(err) == codes.NotFound && strings.Contains(err.Error(), "WORKFLOW_NOT_LOADED") {
		if lerr := w.loadWorkflow(ctx); lerr != nil {
			return lerr
		}
		req.Workflow = w.workflow
		reply, err = w.cfg.Lua.EvaluateNextStep(evalCtx, req)
	}
	if err != nil {
		return err
	}
	if reply.GetExpectedTaskVersion() != taskVersion ||
		reply.GetExpectedCheckpointVersion() != cpVersion {
		return status.Error(codes.FailedPrecondition,
			"CHECKPOINT_CONFLICT: Lua 回显版本与提交输入不一致，丢弃旧求值响应")
	}
	digest, err := WorkflowInputsDigest(inputs, confirmed, 1, nil)
	if err != nil {
		return err
	}
	if _, err := w.st.CommitWorkflowStep(ctx, w.cfg.SiteID, &WorkflowStepCommit{
		TaskID: taskID, ExpectedTaskVersion: taskVersion, Workflow: workflowRef,
		EvaluationID: evaluationID, InputsDigest: digest,
		ExpectedCheckpointVersion: cpVersion, ConfirmedEvents: confirmed, Reply: reply,
	}); err != nil {
		// 版本/检查点竞争与幂等重放：保留当前状态下一轮重试。
		if status.Code(err) == codes.FailedPrecondition || status.Code(err) == codes.AlreadyExists {
			return nil
		}
		return err
	}
	switch {
	case reply.GetComplete() != nil:
		succeeded := reply.GetComplete().GetSucceeded()
		reason := ""
		if !succeeded {
			reason = reply.GetComplete().GetReason().GetMessage()
			if reason == "" {
				reason = "工作流判定失败"
			}
		}
		w.cfg.Logger.Info("task workflow completed", "taskId", taskID, "succeeded", succeeded)
		return w.st.CompleteTaskExecution(ctx, w.cfg.SiteID, taskID, succeeded, reason)
	case reply.GetAction() != nil:
		// 动作步骤已提交并产生命令意图，下一轮下发执行。
		wmsState := wmsStateForStep(reply.GetStep().GetKey(), reply.GetAction().GetActionType())
		return w.st.MarkTaskRunning(ctx, w.cfg.SiteID, taskID, wmsState)
	case reply.GetWait() != nil, reply.GetReserve() != nil:
		return nil
	}
	return nil
}

// workflowInputs 构造 Lua 求值输入：任务动作序列、车辆与外部标识。
func (w *Worker) workflowInputs(ctx context.Context, taskID, externalID, vehicleID string) (*structpb.Struct, error) {
	rows, err := w.st.db.Query(ctx,
		`SELECT action_type, external_station_code, layer FROM rcs_core.task_actions
		 WHERE task_id=$1 ORDER BY seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	actions := make([]any, 0, 3)
	for rows.Next() {
		var actionType int32
		var station string
		var layer int32
		if err := rows.Scan(&actionType, &station, &layer); err != nil {
			return nil, err
		}
		actions = append(actions, map[string]any{
			"type": taskActionName(actionType), "station": station, "layer": layer,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return structpb.NewStruct(map[string]any{
		"taskId": taskID, "externalTaskId": externalID, "vehicleId": vehicleID,
		"actions": actions,
	})
}

// taskActionName 把 TaskAction.Type 数值映射为流程脚本使用的动作名称。
func taskActionName(t int32) string {
	switch rcsv1.TaskAction_Type(t) {
	case rcsv1.TaskAction_WAIT:
		return "WAIT"
	case rcsv1.TaskAction_STANDBY:
		return "STANDBY"
	case rcsv1.TaskAction_LOAD:
		return "LOAD"
	case rcsv1.TaskAction_UNLOAD:
		return "UNLOAD"
	case rcsv1.TaskAction_CHARGE:
		return "CHARGE"
	case rcsv1.TaskAction_SCAN:
		return "SCAN"
	case rcsv1.TaskAction_WEIGHT:
		return "WEIGHT"
	case rcsv1.TaskAction_MODIFY_VEHICLE_TOKEN:
		return "MODIFY_VEHICLE_TOKEN"
	case rcsv1.TaskAction_WAIT_COUNT_DOWN:
		return "WAIT_COUNT_DOWN"
	}
	return "UNSPECIFIED"
}

// wmsStateForStep 根据步骤键/动作类型推导当前 WMS 投影动作（load/unload）。
func wmsStateForStep(stepKey, actionType string) string {
	key := strings.ToLower(stepKey)
	act := strings.ToLower(actionType)
	switch {
	case strings.HasPrefix(key, "unload") || strings.Contains(act, "unload"):
		return "unload"
	case strings.HasPrefix(key, "load") || strings.Contains(act, "load"):
		return "load"
	}
	return ""
}

// decodeParams 把命令意图参数 JSON 解析为 Struct。
func decodeParams(raw []byte) (*structpb.Struct, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return &structpb.Struct{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 命令参数非法: %v", err)
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 命令参数编码失败: %v", err)
	}
	return s, nil
}

// deviceControlVersion 读取车辆当前设备控制版本（无车辆行返回 0）。
func (w *Worker) deviceControlVersion(ctx context.Context, deviceID string) (uint64, error) {
	var ver int64
	err := w.st.db.QueryRow(ctx,
		`SELECT device_control_version FROM rcs_core.vehicles
		 WHERE vehicle_id=$1 AND site_id=$2`, deviceID, w.cfg.SiteID).Scan(&ver)
	if err == store.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return uint64(ver), nil
}

// nextAttemptNo 计算命令在设备上的下一个尝试号（首次为 1）。
func (w *Worker) nextAttemptNo(ctx context.Context, deviceID, commandID string) (uint32, error) {
	var maxNo int64
	if err := w.st.db.QueryRow(ctx,
		`SELECT coalesce(max(attempt_no),0) FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3`,
		w.cfg.SiteID, deviceID, commandID).Scan(&maxNo); err != nil {
		return 0, err
	}
	return uint32(maxNo) + 1, nil
}

// lastAttempt 返回命令最近一次发送尝试的时间与尝试号（无记录返回零值与 0）。
func (w *Worker) lastAttempt(ctx context.Context, deviceID, commandID string) (time.Time, uint32, error) {
	var sentAt time.Time
	var attemptNo int64
	err := w.st.db.QueryRow(ctx,
		`SELECT sent_at, attempt_no FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC LIMIT 1`,
		w.cfg.SiteID, deviceID, commandID).Scan(&sentAt, &attemptNo)
	if err == store.ErrNoRows {
		return time.Time{}, 0, nil
	}
	if err != nil {
		return time.Time{}, 0, err
	}
	return sentAt, uint32(attemptNo), nil
}

// currentTaskVersion 读取任务当前版本（工作流提交版本复核用）。
func (w *Worker) currentTaskVersion(ctx context.Context, taskID string) (uint64, error) {
	var ver int64
	err := w.st.db.QueryRow(ctx,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, w.cfg.SiteID).Scan(&ver)
	if err == store.ErrNoRows {
		return 0, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	if err != nil {
		return 0, err
	}
	return uint64(ver), nil
}

// recoverStalledSegment 是段末停摆恢复（D+A）：车辆已到本段段末（可信位置 ==
// 段行 to_node）且适配器在 SegmentStallTimeout 内仍无终态证据时，记一条
// recovered 台账、告警，并确认本段 + 创建续段意图（新订单键/新命令重派），
// 避免任务永久停在段末等一个不会到来的证据。只对 partial 段生效。
func (w *Worker) recoverStalledSegment(ctx context.Context, taskID, deviceID string,
	it *workerIntent) (bool, error) {
	if it == nil || it.commandID == "" {
		return false, nil
	}
	orderKey, err := w.st.LatestAttemptOrderKey(ctx, w.cfg.SiteID, deviceID, it.commandID)
	if err != nil || orderKey == "" {
		return false, err
	}
	var ageSeconds float64
	var state, toNode string
	var partial bool
	err = w.st.db.QueryRow(ctx,
		`SELECT EXTRACT(EPOCH FROM (now() - max(sa.sent_at))), oa.segment_state,
		        COALESCE(oa.to_node_id,''),
		        COALESCE((oa.target_pose->>'stepPartial')::boolean, false)
		 FROM rcs_core.order_authorization oa
		 JOIN rcs_core.send_attempts sa
		   ON sa.site_id=oa.site_id AND sa.command_id=oa.command_id
		 WHERE oa.site_id=$1 AND oa.order_key=$2
		 GROUP BY oa.segment_state, oa.to_node_id, oa.target_pose`,
		w.cfg.SiteID, orderKey).Scan(&ageSeconds, &state, &toNode, &partial)
	if err != nil {
		if err == store.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if state != "planned" || !partial || toNode == "" ||
		ageSeconds < w.cfg.SegmentStallTimeout.Seconds() {
		return false, nil
	}
	// 车辆必须已经在本段段末，才有“移动已完成、证据缺失”的停摆语义。
	node, pose, perr := w.vehiclePosition(ctx, deviceID)
	if perr != nil {
		return false, perr
	}
	if !poseUsable(pose) {
		// 段末停摆且定位不可用：既无法恢复也无法重派，单独告警给运维。
		w.cfg.Logger.Warn("stalled segment evidence missing and position unavailable",
			"taskId", taskID, "deviceId", deviceID, "orderKey", orderKey,
			"toNode", toNode, "stalledSeconds", ageSeconds)
		return false, nil
	}
	if node != toNode {
		return false, nil
	}
	w.st.recordOrderContractEvent(ctx, w.cfg.SiteID, taskID, it.commandID,
		w.cfg.OrderContractMode, "recovered", "SEGMENT_STALL_RECOVERED")
	w.cfg.Logger.Warn("stalled segment recovered; re-dispatch continuation with new key",
		"taskId", taskID, "deviceId", deviceID, "orderKey", orderKey,
		"toNode", toNode, "stalledSeconds", ageSeconds,
		"timeoutSeconds", w.cfg.SegmentStallTimeout.Seconds())
	recovered, err := w.st.RecoverStalledSegment(ctx, w.cfg.SiteID, deviceID, taskID, it)
	if err != nil {
		return false, err
	}
	return recovered, nil
}

// segmentEndReached 判断已下发的段订单是否已到段末：读取本步骤最近一条有发送
// 尝试的段订单（**任意段状态**，本命令自己的行优先）的 to_node，与调用方传入的
// 车辆位置快照比较。
//
// 不能只查 segment_state='planned'：设备执行证据由另一条协程落库，证据把本段确认
// 之后本轮的意图快照仍是 attempted，只查 planned 会查不到行而误判“未到段末”，
// 于是车辆明明已在段末却继续走编单分支，把已确认的段再编出一段（幽灵段）。
// 段状态只影响“证据是否已确认”，不改变“车辆是否已到段末”，因此这里不看状态。
//
// 位置快照由 driveIntent 每轮只取一次，并与订单编译共用：若这里自己再读一次，
// 两次读之间的位姿更新会让判定使用旧位置、编单使用新位置，同键订单被重编译成
// 不同内容而撞 SEGMENT_AUTHORIZATION_IMMUTABLE。
//
// 不区分 partial 与末段：只要车辆已到该段 to_node，订单内容就不可再变化（同一
// 订单键重编译必然改变起点/节点集，会撞 SEGMENT_AUTHORIZATION_IMMUTABLE），只能
// 等终态证据；partial 段由停摆恢复确认并换键续段，末段则等终态证据收敛任务。
// 末段（to_node == 站点）到站后同样不重编译，交给终态证据/末段停摆分支。
func (w *Worker) segmentEndReached(ctx context.Context, taskID string, it *workerIntent,
	node string, pose *rcsv1.Pose) (bool, error) {
	var toNode string
	// 同一 command_id 的行排在最前（布尔降序 true 在前）：本段证据是唯一权威；
	// 历史行没有 command_id（迁移前订单）时回退到本步骤最新一条有发送尝试的段行。
	err := w.st.db.QueryRow(ctx,
		`SELECT COALESCE(oa.to_node_id,'')
		 FROM rcs_core.order_authorization oa
		 WHERE oa.site_id=$1 AND oa.task_id=$2 AND oa.step_key=$3
		   AND EXISTS (SELECT 1 FROM rcs_core.send_attempts sa
		                WHERE sa.site_id=oa.site_id AND sa.command_id=oa.command_id)
		 ORDER BY (oa.command_id=$4) DESC,
		          oa.segment_seq DESC, oa.created_at DESC LIMIT 1`,
		w.cfg.SiteID, taskID, it.stepKey, it.commandID).Scan(&toNode)
	if err == store.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if toNode == "" {
		return false, nil
	}
	return node == toNode && poseUsable(pose), nil
}
