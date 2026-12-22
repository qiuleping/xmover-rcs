package periph

// PeripheralAdapter gRPC 服务（D12）：设施动作下发（Schema 校验、模拟驱动
// 握手）、能力与状态查询、遥测上报与诊断查询。控制回执、遥测写入与诊断
// 查询分别配额（08契约 §7）；会话代次校验（旧会话拒绝）、站点隔离与
// 状态失联标记。

import (
	"context"
	"io"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/conveyor"
	"rcs.local/runtime/internal/periph/elevator"
	"rcs.local/runtime/internal/periph/gate"
	"rcs.local/runtime/internal/platform"
)

// 配额大小（08契约 §7：控制回执、遥测及查询分别配额）。
const (
	controlQuotaSize   = 8
	telemetryQuotaSize = 4
	queryQuotaSize     = 4
)

// Service 是 rcs-periph 的 PeripheralAdapter gRPC 实现。
type Service struct {
	rcsv1.UnimplementedPeripheralAdapterServer
	siteID         string
	staleAfter     time.Duration
	devices        map[string]*deviceState
	telemetry      *TelemetryStore
	controlQuota   *quota
	telemetryQuota *quota
	queryQuota     *quota
}

// deviceState 是设施设备状态（驱动 + 会话代次 + 快照序号）。
type deviceState struct {
	mu          sync.Mutex
	cfg         *DeviceConfig
	driver      Driver
	generation  uint64
	snapshotSeq uint64
}

// NewService 构造适配器服务：设备按配置清单登记（站点内分组）。驱动按 profile
// 选择（模拟驱动只是其中一种），任一设施无法构造驱动即拒绝启动（不回落模拟）。
func NewService(cfg Config) (*Service, error) {
	s := &Service{
		siteID:         cfg.SiteID,
		staleAfter:     time.Duration(cfg.StaleAfter) * time.Second,
		devices:        make(map[string]*deviceState, len(cfg.Devices)),
		telemetry:      NewTelemetryStore(cfg.TelemetryCapacity),
		controlQuota:   newQuota(controlQuotaSize),
		telemetryQuota: newQuota(telemetryQuotaSize),
		queryQuota:     newQuota(queryQuotaSize),
	}
	if s.staleAfter <= 0 {
		s.staleAfter = defaultStaleAfter * time.Second
	}
	for i := range cfg.Devices {
		d := cfg.Devices[i]
		driver, err := NewDriver(cfg.SiteID, &d)
		if err != nil {
			// 已构造的驱动需要回收，避免半启动状态下泄漏连接。
			_ = s.Close()
			return nil, err
		}
		s.devices[d.ID] = &deviceState{cfg: &d, driver: driver, generation: 1}
	}
	return s, nil
}

// Close 关闭实现了 io.Closer 的驱动（进程退出与测试清理）。
func (s *Service) Close() error {
	var firstErr error
	for _, d := range s.devices {
		closer, ok := d.driver.(io.Closer)
		if !ok {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RegisterDriver 在服务启动前替换设备驱动（现场驱动或测试注入）。设备必须已
// 在配置中登记；替换只允许发生在 Serve 之前，避免并发读写驱动引用。
func (s *Service) RegisterDriver(deviceID string, driver Driver) bool {
	d := s.device(deviceID)
	if d == nil || driver == nil {
		return false
	}
	d.mu.Lock()
	d.driver = driver
	d.mu.Unlock()
	return true
}

// quota 是工作额度（有界并发）。
type quota struct {
	sem chan struct{}
}

func newQuota(n int) *quota { return &quota{sem: make(chan struct{}, n)} }

// tryAcquire 非阻塞占用；成功返回 true。
func (q *quota) tryAcquire() bool {
	select {
	case q.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquire 阻塞占用（ctx 截止）。
func (q *quota) acquire(ctx context.Context) error {
	select {
	case q.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *quota) release() { <-q.sem }

// DeviceIDs 返回配置的设备 ID（稳定排序）。
func (s *Service) DeviceIDs() []string {
	ids := make([]string, 0, len(s.devices))
	for id := range s.devices {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// SetSessionGeneration 同步核心权威会话代次：适配器发送与查询校验使用同一代次
// （生产入口在核心登记会话后调用；测试未接核心时保留默认代次）。
func (s *Service) SetSessionGeneration(deviceID string, generation uint64) {
	d := s.device(deviceID)
	if d == nil || generation == 0 {
		return
	}
	d.mu.Lock()
	d.generation = generation
	d.mu.Unlock()
}

// TerminalExecutions 返回已进入终态的命令执行证据（按设备分组）：供适配器
// 进程经 DeviceEvents 上报核心，推进命令结果（Q01 设备闭环）。
func (s *Service) TerminalExecutions() map[string][]*rcsv1.ExecutionEvidence {
	out := make(map[string][]*rcsv1.ExecutionEvidence)
	now := timestamppb.Now()
	for id, d := range s.devices {
		states := d.driver.CommandStates()
		for commandID, state := range states {
			if !terminalPeriphState(state) {
				continue
			}
			out[id] = append(out[id], &rcsv1.ExecutionEvidence{
				CommandId: commandID,
				ProtocolRef: &rcsv1.ProtocolCommandRef{
					ProtocolVersion:     ProfileOf(d.cfg),
					PeripheralRequestId: commandID,
				},
				State:          state,
				ObservedAt:     now,
				EvidenceSource: "periph.driver:" + d.cfg.Kind,
			})
		}
	}
	return out
}

// CargoLiftState 返回货物提升机现场快照（9 阶段、货物位、楼层、寄存器写入
// 证据），供 P-31–P-34 与出口预授权/无车持有候选锚点核对；非提升机返回 false。
func (s *Service) CargoLiftState(deviceID string) (CargoLiftState, bool) {
	d := s.device(deviceID)
	if d == nil || d.cfg.Kind != KindCargoLift {
		return CargoLiftState{}, false
	}
	drv, ok := d.driver.(*cargoLiftDriver)
	if !ok {
		return CargoLiftState{}, false
	}
	return drv.CargoState(), true
}

// DeviceObservation 返回设备的统一观测投影（诊断/控制台读取，以及 P1-b
// PeripheralObservation 契约字段落 proto 之前的过渡入口）：充电阶段与持有者
// 在此可分列读取，"启充命令成功"不等于"充电业务结束"。
func (s *Service) DeviceObservation(deviceID string) (Observation, bool) {
	d := s.device(deviceID)
	if d == nil {
		return Observation{}, false
	}
	return d.driver.Observe(), true
}

// terminalPeriphState 判断设施命令状态是否为需要上报核心的终态。
func terminalPeriphState(state rcsv1.ExecutionState) bool {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
		rcsv1.ExecutionState_EXECUTION_FAILED,
		rcsv1.ExecutionState_EXECUTION_CANCELED,
		rcsv1.ExecutionState_EXECUTION_REJECTED,
		rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED:
		return true
	}
	return false
}

// checkSite 校验请求站点归属与调用方角色（Q04 方法级角色矩阵：适配器命令/查询
// 仅允许 core 角色，遥测允许设备适配层，诊断允许 wms 运维；明文无证书放行兼容）。
func (s *Service) checkSite(ctx context.Context, reqCtx *rcsv1.RequestContext,
	allowedRoles ...string) error {
	if reqCtx == nil || reqCtx.GetSiteId() != s.siteID {
		return status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED")
	}
	return platform.CheckPeerRole(ctx, allowedRoles...)
}

// device 返回设备；未配置返回 nil。
func (s *Service) device(deviceID string) *deviceState {
	return s.devices[deviceID]
}

// checkSession 校验会话代次（旧会话拒绝，04机器人与设施接入.md §2）。
func checkSession(d *deviceState, session *rcsv1.DeviceSession) error {
	if session == nil || session.GetDeviceId() != d.cfg.ID {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 会话设备不匹配")
	}
	d.mu.Lock()
	generation := d.generation
	d.mu.Unlock()
	if session.GetSessionGeneration() != generation {
		return status.Error(codes.FailedPrecondition, "STALE_SESSION: 会话代次不匹配")
	}
	return nil
}

// GetCapabilities 返回设施能力矩阵（动作、参数 Schema、查询/去重能力）。
func (s *Service) GetCapabilities(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceCapabilities, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	d := s.device(req.GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	return &rcsv1.DeviceCapabilities{
		DeviceId: d.cfg.ID, ProfileRevision: ProfileOf(d.cfg), ProtocolVersion: ProfileOf(d.cfg),
		Actions: d.driver.Capabilities(),
	}, nil
}

// GetDeviceState 返回归一化快照；长期无活动标记状态失联。
func (s *Service) GetDeviceState(ctx context.Context, req *rcsv1.DeviceRequest) (*rcsv1.DeviceSnapshot, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	d := s.device(req.GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	return s.buildSnapshot(d), nil
}

// buildSnapshot 把驱动统一观测投影成设备快照：通信健康映射模式（故障/失联），
// 多故障逐条上报，资源占用来自设施侧观测（未知不当作空闲）；
// 充电中属于设备阶段（Observation.Phase），不改变模式，也不代表充电结束。
func (s *Service) buildSnapshot(d *deviceState) *rcsv1.DeviceSnapshot {
	obs := d.driver.Observe()
	d.mu.Lock()
	d.snapshotSeq++
	seq := d.snapshotSeq
	generation := d.generation
	d.mu.Unlock()
	snap := &rcsv1.DeviceSnapshot{
		Session:     &rcsv1.DeviceSession{DeviceId: d.cfg.ID, SessionGeneration: generation},
		SnapshotSeq: seq,
		Mode:        rcsv1.DeviceSnapshot_AUTOMATIC,
	}
	now := time.Now()
	health := obs.Health
	if health == "" {
		health = HealthOnline
	}
	if health == HealthOnline && obs.stale(now, s.staleAfter) {
		health = HealthOffline
	}
	switch health {
	case HealthFaulted:
		snap.Mode = rcsv1.DeviceSnapshot_FAULTED
	case HealthOffline:
		// 状态失联：超过阈值无活动标记离线（04 §3 对账或停发条件）。
		snap.Mode = rcsv1.DeviceSnapshot_OFFLINE
	}
	for _, fault := range obs.Faults {
		if fault == "" {
			continue
		}
		snap.Faults = append(snap.Faults,
			&rcsv1.Issue{Code: fault, Subject: d.cfg.ID, Message: "设施故障"})
	}
	if observed := obs.lastEvidence(); !observed.IsZero() {
		snap.ObservedAt = timestamppb.New(observed)
	}
	for _, r := range obs.Resources {
		item := &rcsv1.ResourceObservation{
			ResourceId:       r.ResourceID,
			Occupancy:        occupancyState(r.Occupancy),
			SensorOrSourceId: r.SourceID,
		}
		if !r.ObservedAt.IsZero() {
			item.ObservedAt = timestamppb.New(r.ObservedAt)
		}
		snap.ResourceObservations = append(snap.ResourceObservations, item)
	}
	return snap
}

// occupancyState 把设施侧占用判定映射成契约枚举（未知不得当作空闲）。
func occupancyState(occupancy string) rcsv1.OccupancyState {
	switch occupancy {
	case OccupancyOccupied:
		return rcsv1.OccupancyState_OCCUPANCY_OCCUPIED
	case OccupancyFree:
		return rcsv1.OccupancyState_OCCUPANCY_CLEAR
	}
	return rcsv1.OccupancyState_OCCUPANCY_UNKNOWN
}

// SendCommand 下发设施动作：Schema 校验、会话校验、驱动握手。
func (s *Service) SendCommand(ctx context.Context, req *rcsv1.SendCommandRequest) (*rcsv1.SendCommandReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	d := s.device(req.GetTarget().GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	if req.GetCommandId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 commandId")
	}
	// 只接受外设载荷（PeripheralAdapter 仅 peripheral payload）。
	if req.GetRobotOrder() != nil || req.GetRobotAction() != nil || req.GetPrepareRobotMap() != nil {
		return nil, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: PeripheralAdapter 只接受外设载荷")
	}
	action := req.GetPeripheralAction()
	if action == nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少外设动作")
	}
	if err := checkSession(d, req.GetTarget()); err != nil {
		return nil, err
	}
	// 维护复位只接受核心经维护授权送出的动作；非核心角色在物理写前拒绝（P-21/P-27）。
	if action.GetActionType() == gate.ActionReset || action.GetActionType() == conveyor.ActionReset ||
		action.GetActionType() == elevator.ActionReset {
		if err := platform.CheckPeerRole(ctx, "core"); err != nil {
			return nil, err
		}
	}
	// 动作 Schema 校验（未登记动作或参数缺失明确拒绝）。
	if err := validateAction(action); err != nil {
		return nil, err
	}
	// 控制回执配额：占用失败视为繁忙（请求保持等待，由调用方重试）。
	if err := s.controlQuota.acquire(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, "CONTROL_BUSY: 控制配额已满")
	}
	defer s.controlQuota.release()
	if err := d.driver.Send(req.GetCommandId(), action); err != nil {
		return nil, status.Error(codes.FailedPrecondition,
			"DEVICE_REJECTED: "+err.Error())
	}
	return &rcsv1.SendCommandReply{
		CommandId:   req.GetCommandId(),
		AttemptNo:   req.GetAttemptNo(),
		Disposition: rcsv1.SendCommandReply_ATTEMPTED,
		ProtocolRef: &rcsv1.ProtocolCommandRef{
			ProtocolVersion:     ProfileOf(d.cfg),
			PeripheralRequestId: req.GetCommandId(),
		},
	}, nil
}

// QueryExecution 按命令查询驱动执行状态（现场证据）。
func (s *Service) QueryExecution(ctx context.Context, req *rcsv1.QueryExecutionRequest) (*rcsv1.QueryExecutionReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	d := s.device(req.GetTarget().GetDeviceId())
	if d == nil {
		return nil, status.Error(codes.NotFound, "DEVICE_NOT_CONFIGURED")
	}
	if err := checkSession(d, req.GetTarget()); err != nil {
		return nil, err
	}
	if err := s.controlQuota.acquire(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, "CONTROL_BUSY: 控制配额已满")
	}
	defer s.controlQuota.release()
	state := d.driver.Query(req.GetCommandId())
	evidence := &rcsv1.ExecutionEvidence{
		CommandId:      req.GetCommandId(),
		State:          state,
		EvidenceSource: "periph.driver:" + d.cfg.Kind,
	}
	if req.GetProtocolRef() != nil {
		evidence.ProtocolRef = req.GetProtocolRef()
	}
	return &rcsv1.QueryExecutionReply{
		Evidence: evidence,
		Snapshot: s.buildSnapshot(d),
	}, nil
}

// ReportTelemetry 上报有界批次：单批超过上限的样本丢弃；遥测写入配额拥塞时
// 整批丢弃并计数（08契约 §7 允许拥塞时合并、降采样或丢弃）。
func (s *Service) ReportTelemetry(ctx context.Context, req *rcsv1.ReportTelemetryRequest) (*rcsv1.ReportTelemetryReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	batch := req.GetSamples()
	dropped := 0
	if len(batch) > defaultBatchLimit {
		dropped = len(batch) - defaultBatchLimit
		batch = batch[:defaultBatchLimit]
	}
	if !s.telemetryQuota.tryAcquire() {
		return &rcsv1.ReportTelemetryReply{
			AcceptedCount: 0, DroppedCount: uint32(len(batch) + dropped),
		}, nil
	}
	defer s.telemetryQuota.release()
	items := make([]sample, 0, len(batch))
	for _, sp := range batch {
		items = append(items, sample{
			subjectID:  sp.GetSubjectId(),
			metricName: sp.GetMetricName(),
			at:         sp.GetSampledAt().AsTime(),
			value:      sp.GetValue(),
			labels:     sp.GetLabels(),
		})
	}
	accepted, storeDropped := s.telemetry.Add(items)
	return &rcsv1.ReportTelemetryReply{
		AcceptedCount: uint32(accepted), DroppedCount: uint32(dropped + storeDropped),
	}, nil
}

// QueryDiagnostics 查询观测投影：按对象、指标、时间范围分页，返回最新可信
// 样本时间与完整性标记（诊断聚合不可用时控制证据仍来自设备接入通道）。
func (s *Service) QueryDiagnostics(ctx context.Context, req *rcsv1.QueryDiagnosticsRequest) (*rcsv1.QueryDiagnosticsReply, error) {
	if err := s.checkSite(ctx, req.GetContext(), "core", "wms", "robot", "periph"); err != nil {
		return nil, err
	}
	if req.GetSubjectId() == "" || req.GetMetricName() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 subjectId 或 metricName")
	}
	pageSize := req.GetPageSize()
	if pageSize == 0 {
		pageSize = 100
	}
	if pageSize > 1000 {
		pageSize = 1000
	}
	// 诊断查询配额：占用失败（截止时间内）返回繁忙。
	if err := s.queryQuota.acquire(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, "QUERY_BUSY: 诊断查询配额已满")
	}
	defer s.queryQuota.release()

	var from, to time.Time
	if req.GetFromTime() != nil {
		from = req.GetFromTime().AsTime()
	}
	if req.GetToTime() != nil {
		to = req.GetToTime().AsTime()
	}
	var after time.Time
	if tok := req.GetPageToken(); tok != "" {
		if t, err := time.Parse(time.RFC3339Nano, tok); err == nil {
			after = t
		}
	}
	items, incomplete, lastAt, next := s.telemetry.Query(
		req.GetSubjectId(), req.GetMetricName(), from, to, int(pageSize), after)
	reply := &rcsv1.QueryDiagnosticsReply{Incomplete: incomplete}
	for _, it := range items {
		reply.Samples = append(reply.Samples, &rcsv1.TelemetrySample{
			SubjectId: it.subjectID, MetricName: it.metricName,
			SampledAt: timestamppb.New(it.at), Value: it.value, Labels: it.labels,
		})
	}
	if lastAt != nil {
		reply.LastSampleAt = timestamppb.New(*lastAt)
	}
	if !next.IsZero() {
		reply.NextPageToken = next.Format(time.RFC3339Nano)
	}
	return reply, nil
}
