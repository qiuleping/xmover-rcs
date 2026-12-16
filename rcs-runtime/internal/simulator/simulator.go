package simulator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Simulator 组装 WMS 驱动、回调接收端、VDA 5050 车辆与设施模拟，
// 对外提供控制 API（统计、故障注入与场景重放）。
type Simulator struct {
	cfg      SimConfig
	logger   *slog.Logger
	rec      *Recorder
	driver   *WMSDriver
	receiver *CallbackReceiver

	vehicles   []*VehicleSim
	facilities []*FacilitySim
	ready      atomic.Bool

	cbListener   net.Listener
	cbServer     *http.Server
	ctrlListener net.Listener
	ctrlServer   *http.Server
	callbackURL  string
	controlAddr  string

	scenarioMu     sync.Mutex
	scenarioClient mqtt.Client
}

// New 构造仿真器（不连接外部依赖，Start 时启动）。
func New(cfg SimConfig, logger *slog.Logger) *Simulator {
	rec := NewRecorder(cfg.Seed)
	s := &Simulator{
		cfg:      cfg,
		logger:   logger,
		rec:      rec,
		driver:   NewWMSDriver(cfg.APIAddr, cfg.WMSClientID, rec),
		receiver: NewCallbackReceiver(rec, cfg.CBFailFirst, cfg.CBDedup),
	}
	for _, spec := range cfg.Vehicles {
		s.vehicles = append(s.vehicles, NewVehicle(spec.ID, spec.Version, cfg.Namespace, cfg.MQTTAddr, rec, logger))
	}
	for _, item := range cfg.Facilities {
		parts := splitFacility(item)
		s.facilities = append(s.facilities, NewFacility(parts[0], parts[1], rec))
	}
	return s
}

// splitFacility 拆分 "id:kind"。
func splitFacility(item string) []string {
	for i := 0; i < len(item); i++ {
		if item[i] == ':' {
			return []string{item[:i], item[i+1:]}
		}
	}
	return []string{item, ""}
}

// Start 启动回调接收端与控制 API，并连接仿真车辆（MQTT）。
func (s *Simulator) Start(ctx context.Context) error {
	// 回调接收端：WMS 回传落点，凭据与连接均指向测试环境。
	if err := s.listenCallback(); err != nil {
		return err
	}
	if err := s.listenControl(); err != nil {
		return err
	}
	if s.cfg.MQTTAddr != "" {
		go s.connectVehicles(ctx)
	} else {
		s.logger.Warn("MQTT 未配置，仿真车辆不连接")
	}
	s.ready.Store(true)
	s.logger.Info("simulator started",
		"siteId", s.cfg.SiteID, "seed", s.cfg.Seed,
		"controlAddr", s.controlAddr, "callbackURL", s.callbackURL, "mqtt", s.cfg.MQTTAddr)
	return nil
}

// Stop 关闭监听并断开车辆。
func (s *Simulator) Stop(ctx context.Context) {
	s.ready.Store(false)
	if s.ctrlServer != nil {
		_ = s.ctrlServer.Shutdown(ctx)
	}
	if s.cbServer != nil {
		_ = s.cbServer.Shutdown(ctx)
	}
	for _, v := range s.vehicles {
		v.Disconnect()
	}
	s.scenarioMu.Lock()
	if s.scenarioClient != nil {
		s.scenarioClient.Disconnect(50)
	}
	s.scenarioMu.Unlock()
	s.logger.Info("simulator stopped")
}

// ControlAddr 返回控制 API 实际监听地址。
func (s *Simulator) ControlAddr() string { return s.controlAddr }

// CallbackURL 返回回调接收端基础 URL。
func (s *Simulator) CallbackURL() string { return s.callbackURL }

// Driver 返回 WMS 驱动。
func (s *Simulator) Driver() *WMSDriver { return s.driver }

// Records 返回固定种子记录的全部事件。
func (s *Simulator) Records() []Record { return s.rec.Records() }

// Vehicle 按 ID 返回车辆。
func (s *Simulator) Vehicle(id string) (*VehicleSim, bool) {
	for _, v := range s.vehicles {
		if v.id == id {
			return v, true
		}
	}
	return nil, false
}

// Facility 按 ID 返回设施。
func (s *Simulator) Facility(id string) (*FacilitySim, bool) {
	for _, f := range s.facilities {
		if f.id == id {
			return f, true
		}
	}
	return nil, false
}

// listenCallback 启动回调接收端 HTTP 服务。
func (s *Simulator) listenCallback() error {
	ln, err := net.Listen("tcp", s.cfg.CallbackAddr)
	if err != nil {
		return fmt.Errorf("监听回调接收端 %s 失败: %w", s.cfg.CallbackAddr, err)
	}
	s.cbListener = ln
	s.callbackURL = "http://" + ln.Addr().String()
	s.cbServer = &http.Server{
		Handler:           s.receiver.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() { _ = s.cbServer.Serve(ln) }()
	return nil
}

// listenControl 启动控制 API（健康探针 + 仿真控制）。
func (s *Simulator) listenControl() error {
	ln, err := net.Listen("tcp", s.cfg.ControlAddr)
	if err != nil {
		return fmt.Errorf("监听控制 API %s 失败: %w", s.cfg.ControlAddr, err)
	}
	s.ctrlListener = ln
	s.controlAddr = ln.Addr().String()
	s.ctrlServer = &http.Server{
		Handler:           s.controlHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() { _ = s.ctrlServer.Serve(ln) }()
	return nil
}

// connectVehicles 连接全部车辆，失败时按退避重试直到上下文取消。
func (s *Simulator) connectVehicles(ctx context.Context) {
	for _, v := range s.vehicles {
		for {
			if err := v.Connect(ctx); err == nil {
				break
			} else if ctx.Err() != nil {
				return
			} else {
				s.logger.Warn("vehicle connect retry", "vehicle", v.id, "reason", err.Error())
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
	}
}

// Stats 返回仿真统计：消息/状态/物理动作计数、入账次数与设备状态。
func (s *Simulator) Stats() map[string]any {
	actions := map[string]int64{}
	bookings := map[string]int64{}
	for k, v := range s.rec.Counts() {
		switch {
		case len(k) > 7 && k[:7] == "action:":
			actions[k[7:]] = v
		case len(k) > 8 && k[:8] == "booking:":
			bookings[k[8:]] = v
		}
	}
	vehicles := make([]map[string]any, 0, len(s.vehicles))
	for _, v := range s.vehicles {
		vehicles = append(vehicles, v.Status())
	}
	facilities := make([]map[string]any, 0, len(s.facilities))
	for _, f := range s.facilities {
		facilities = append(facilities, f.Status())
	}
	return map[string]any{
		"siteId":            s.cfg.SiteID,
		"seed":              s.cfg.Seed,
		"messagesReceived":  s.rec.SumCount("msg_recv"),
		"messagesPublished": s.rec.SumCount("msg_pub"),
		"statesPublished":   s.rec.SumCount("state"),
		"actions":           actions,
		"bookings":          bookings,
		"receiver":          s.receiver.Stats(),
		"vehicles":          vehicles,
		"facilities":        facilities,
	}
}

// controlHandler 组装控制 API 与健康探针。
func (s *Simulator) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("GET /api/v1/sim/stats", s.stats)
	mux.HandleFunc("GET /api/v1/sim/records", s.records)
	mux.HandleFunc("POST /api/v1/sim/scenario", s.scenario)
	mux.HandleFunc("POST /api/v1/sim/vehicles/{id}/fault", s.vehicleFault)
	mux.HandleFunc("POST /api/v1/sim/facilities/{id}/fault", s.facilityFault)
	mux.HandleFunc("POST /api/v1/sim/facilities/{id}/command", s.facilityCommand)
	mux.HandleFunc("POST /api/v1/sim/receiver/config", s.receiverConfig)
	return mux
}

// health 与 readyz 探针（与平台探针同语义，service 固定为仿真器）。
func (s *Simulator) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"service": "rcs-simulator", "status": "ok"})
}

func (s *Simulator) readyz(w http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"service": "rcs-simulator", "status": "notReady"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": "rcs-simulator", "status": "ready"})
}

func (s *Simulator) stats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Stats())
}

func (s *Simulator) records(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"records": s.rec.Records()})
}

// scenario 触发固定种子场景重放。
func (s *Simulator) scenario(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "报文解析失败"})
		return
	}
	records, err := s.RunScenario(r.Context(), req.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "records": records})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": records})
}

// vehicleFault 注入/清除车辆故障。
func (s *Simulator) vehicleFault(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	v, ok := s.Vehicle(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "车辆不存在"})
		return
	}
	var req struct {
		Fault string `json:"fault"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "报文解析失败"})
		return
	}
	switch req.Fault {
	case "", faultDuplicateState, faultOutOfOrder, faultDropReceipt, faultDisconnect:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未知故障模式 " + req.Fault})
		return
	}
	v.SetFault(req.Fault)
	writeJSON(w, http.StatusOK, map[string]any{"vehicle": id, "fault": req.Fault})
}

// facilityFault 注入/清除设施故障。
func (s *Simulator) facilityFault(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f, ok := s.Facility(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "设施不存在"})
		return
	}
	var req struct {
		Fault string `json:"fault"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "报文解析失败"})
		return
	}
	f.SetFault(req.Fault)
	writeJSON(w, http.StatusOK, map[string]any{"facility": id, "fault": req.Fault})
}

// facilityCommand 驱动设施动作。
func (s *Simulator) facilityCommand(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f, ok := s.Facility(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "设施不存在"})
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "报文解析失败"})
		return
	}
	if err := f.Command(req.Action); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, f.Status())
}

// receiverConfig 调整回调接收端失败/去重策略。
func (s *Simulator) receiverConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FailFirst int  `json:"failFirst"`
		Dedup     bool `json:"dedup"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "报文解析失败"})
		return
	}
	s.receiver.SetPolicy(req.FailFirst, req.Dedup)
	writeJSON(w, http.StatusOK, s.receiver.Stats())
}

// writeJSON 写 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
