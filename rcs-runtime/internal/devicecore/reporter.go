// Package devicecore 提供设备适配器面向核心 DeviceEvents 服务的上报客户端
// （Q01 生产闭环）：登记会话代次、按序上报设备状态快照与可靠控制事件
// （执行证据），重试时复用同一 eventId 与 controlSeq，避免序号缺口触发冻结。
package devicecore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// Reporter 是单个设备的面向上报器：维护核心会话代次、快照序号与事件序号。
// 方法由适配器进程的上报循环单协程调用，内部加锁保证并发安全。
type Reporter struct {
	client          rcsv1.DeviceEventsClient
	siteID          string
	deviceID        string
	connectionBase  string
	profileRevision string
	now             func() time.Time
	// epoch 提供当前站点代次（D18）：会话登记与证据上报携带 dispatchEpoch，
	// 未配置 HA 门禁时为 nil，请求不携带代次。
	epoch func() *uint64

	mu           sync.Mutex
	connectionID string
	generation   uint64
	lastSnapSeq  uint64
	fullReported bool
	lastEpoch    uint64
	epochSeen    bool
	controlSeq   uint64
	pending      *pendingControl
	reported     map[string]bool
}

// pendingControl 是尚未被核心确认的控制事件（重试复用同一 eventId 与序号）。
type pendingControl struct {
	eventID string
	seq     uint64
	req     *rcsv1.ReportControlEventRequest
}

// NewReporter 构造设备上报器；connectionBase 在进程内稳定，重连时附加后缀区分连接。
func NewReporter(client rcsv1.DeviceEventsClient, siteID, deviceID, connectionBase,
	profileRevision string) *Reporter {
	return &Reporter{
		client:          client,
		siteID:          siteID,
		deviceID:        deviceID,
		connectionBase:  connectionBase + "-" + deviceID,
		profileRevision: profileRevision,
		now:             time.Now,
		reported:        make(map[string]bool),
	}
}

// Generation 返回最近一次登记的会话代次（0 表示尚未登记）。
func (r *Reporter) Generation() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.generation
}

// EnsureSession 向核心登记设备会话：读取当前代次后按比较版本建立新连接；
// 版本冲突（其他连接已推进）重新读取重试；同一连接重放保持幂等。
func (r *Reporter) EnsureSession(ctx context.Context) (uint64, error) {
	r.mu.Lock()
	connID := r.connectionBase
	r.mu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		cur, err := r.client.GetDeviceSession(ctx, &rcsv1.DeviceRequest{
			Context:  r.reqCtx("session-get"),
			DeviceId: r.deviceID,
		})
		if err != nil {
			return 0, err
		}
		reply, err := r.client.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
			Context:                   r.reqCtx("session-start"),
			DeviceId:                  r.deviceID,
			ConnectionId:              connID,
			ExpectedSessionGeneration: cur.GetSessionGeneration(),
			DeviceProfileRevision:     r.profileRevision,
		})
		if err == nil {
			gen := reply.GetSessionGeneration()
			r.mu.Lock()
			changed := r.generation != gen
			r.generation = gen
			r.connectionID = connID
			if changed {
				// 新会话建立新基线：重置会话内事件序号，快照基线标记为全量。
				r.fullReported = false
				r.controlSeq = 0
				r.pending = nil
			}
			r.mu.Unlock()
			return gen, nil
		}
		lastErr = err
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "VERSION_CONFLICT") {
			return 0, err
		}
	}
	return 0, lastErr
}

// reconnectSession 在核心返回旧会话/序号缺口时以新连接标识重建会话，返回新代次。
func (r *Reporter) reconnectSession(ctx context.Context) (uint64, error) {
	r.mu.Lock()
	base := r.connectionBase
	r.mu.Unlock()
	connID := fmt.Sprintf("%s-r%d", base, r.now().UnixNano())
	cur, err := r.client.GetDeviceSession(ctx, &rcsv1.DeviceRequest{
		Context:  r.reqCtx("session-get"),
		DeviceId: r.deviceID,
	})
	if err != nil {
		return 0, err
	}
	reply, err := r.client.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
		Context:                   r.reqCtx("session-start"),
		DeviceId:                  r.deviceID,
		ConnectionId:              connID,
		ExpectedSessionGeneration: cur.GetSessionGeneration(),
		DeviceProfileRevision:     r.profileRevision,
	})
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	r.generation = reply.GetSessionGeneration()
	r.connectionID = connID
	r.fullReported = false
	r.controlSeq = 0
	r.pending = nil
	gen := r.generation
	r.mu.Unlock()
	return gen, nil
}

// ReportSnapshot 上报设备状态快照：覆盖核心会话代次，快照序号跨会话单调递增
// （按纳秒时间与本地上次值取大），首次上报携带 fullSnapshot 建立基线。
func (r *Reporter) ReportSnapshot(ctx context.Context, snap *rcsv1.DeviceSnapshot) error {
	if snap == nil {
		return nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		r.mu.Lock()
		gen := r.generation
		r.mu.Unlock()
		if gen == 0 {
			var err error
			gen, err = r.EnsureSession(ctx)
			if err != nil {
				return err
			}
		}
		out := proto.Clone(snap).(*rcsv1.DeviceSnapshot)
		r.mu.Lock()
		seq := uint64(r.now().UnixNano())
		if seq <= r.lastSnapSeq {
			seq = r.lastSnapSeq + 1
		}
		r.lastSnapSeq = seq
		full := !r.fullReported
		r.mu.Unlock()
		out.Session = &rcsv1.DeviceSession{DeviceId: r.deviceID, SessionGeneration: gen}
		out.SnapshotSeq = seq
		_, err := r.client.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
			Context:      r.reqCtx("state"),
			Snapshot:     out,
			FullSnapshot: full,
		})
		if err == nil {
			r.mu.Lock()
			r.fullReported = true
			r.mu.Unlock()
			return nil
		}
		if status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "STALE_SESSION") && attempt == 0 {
			if _, rerr := r.reconnectSession(ctx); rerr != nil {
				return err
			}
			continue
		}
		return err
	}
	return nil
}

// ReportExecution 上报执行证据：eventId 由设备+命令+终态派生，重复证据直接跳过；
// 未确认事件保留待重试，成功后才推进会话内 controlSeq，避免产生序号缺口。
func (r *Reporter) ReportExecution(ctx context.Context, ev *rcsv1.ExecutionEvidence) error {
	if ev == nil || ev.GetCommandId() == "" {
		return nil
	}
	eventID := fmt.Sprintf("ev-%s-%s-%s", r.deviceID, ev.GetCommandId(), ev.GetState().String())
	r.mu.Lock()
	if r.reported[eventID] {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		// 先重试未确认的旧事件，保持同会话 controlSeq 连续。
		if err := r.flushPending(ctx); err != nil {
			return err
		}
		r.mu.Lock()
		if r.reported[eventID] {
			r.mu.Unlock()
			return nil
		}
		if r.generation == 0 {
			r.mu.Unlock()
			if _, err := r.EnsureSession(ctx); err != nil {
				return err
			}
			continue
		}
		seq := r.controlSeq + 1
		observedAt := ev.GetObservedAt()
		if observedAt == nil {
			observedAt = timestamppb.New(r.now())
		}
		req := &rcsv1.ReportControlEventRequest{
			Context:    r.reqCtx("control"),
			Session:    &rcsv1.DeviceSession{DeviceId: r.deviceID, SessionGeneration: r.generation},
			EventId:    eventID,
			ControlSeq: seq,
			ObservedAt: observedAt,
			Evidence:   &rcsv1.ReportControlEventRequest_Execution{Execution: proto.Clone(ev).(*rcsv1.ExecutionEvidence)},
		}
		r.mu.Unlock()
		_, err := r.client.ReportControlEvent(ctx, req)
		if err == nil {
			r.mu.Lock()
			r.reported[eventID] = true
			r.controlSeq = seq
			r.pending = nil
			r.mu.Unlock()
			return nil
		}
		// 旧会话或序号缺口：以新连接重建会话后按新会话序号重试一次。
		if status.Code(err) == codes.FailedPrecondition &&
			(strings.Contains(err.Error(), "STALE_SESSION") || strings.Contains(err.Error(), "CONTROL_SEQ_GAP")) &&
			attempt == 0 {
			if _, rerr := r.reconnectSession(ctx); rerr != nil {
				return err
			}
			continue
		}
		r.mu.Lock()
		r.pending = &pendingControl{eventID: eventID, seq: seq, req: req}
		r.mu.Unlock()
		return err
	}
	return nil
}

// flushPending 重试未确认的控制事件（同 eventId 与 controlSeq）；成功后推进序号。
func (r *Reporter) flushPending(ctx context.Context) error {
	r.mu.Lock()
	p := r.pending
	r.mu.Unlock()
	if p == nil {
		return nil
	}
	_, err := r.client.ReportControlEvent(ctx, p.req)
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition &&
			(strings.Contains(err.Error(), "STALE_SESSION") || strings.Contains(err.Error(), "CONTROL_SEQ_GAP")) {
			if _, rerr := r.reconnectSession(ctx); rerr != nil {
				return err
			}
			return nil
		}
		return err
	}
	r.mu.Lock()
	r.reported[p.eventID] = true
	r.controlSeq = p.seq
	r.pending = nil
	r.mu.Unlock()
	return nil
}

// SetDispatchEpochProvider 设置站点代次来源（D18，供 rcs-core 校验会话与证据代次）。
func (r *Reporter) SetDispatchEpochProvider(fn func() *uint64) {
	r.epoch = fn
}

// SetGateEpochSource 从 HA dispatch 门禁目录读取站点代次（目录为空时不设置）。
func (r *Reporter) SetGateEpochSource(gateDir string) {
	if strings.TrimSpace(gateDir) == "" {
		return
	}
	r.epoch = ha.NewGateEpochSource(gateDir, ha.GateDispatch)
}

// reqCtx 构造统一请求上下文（站点隔离与追踪），配置代次来源时携带 dispatchEpoch。
// 站点代次变化意味着旧会话作废（20 §5.2）：本地下次上报前重新登记会话并强制
// 全量快照，重建位姿、载荷、模式与活跃协议命令基线。
func (r *Reporter) reqCtx(requestID string) *rcsv1.RequestContext {
	reqCtx := &rcsv1.RequestContext{SiteId: r.siteID, RequestId: requestID}
	if r.epoch == nil {
		return reqCtx
	}
	epoch := r.epoch()
	reqCtx.DispatchEpoch = epoch
	if epoch == nil {
		return reqCtx
	}
	r.mu.Lock()
	if r.epochSeen && r.lastEpoch != *epoch {
		// 代次推进：清空会话代次与全量基线，下一轮 ReportSnapshot 重新登记会话。
		r.generation = 0
		r.fullReported = false
	}
	r.lastEpoch = *epoch
	r.epochSeen = true
	r.mu.Unlock()
	return reqCtx
}
