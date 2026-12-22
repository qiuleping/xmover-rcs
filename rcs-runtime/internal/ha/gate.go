package ha

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HA 门禁文件名（20 §4.3、§14.3）：/run/rcs-ha 下两个独立授权文件。
//   - ingress.approved 放行入口（VIP/Nginx/MQTT）与设备接入；
//   - dispatch.approved 放行设备发令、调度提交、Outbox 投递与激活切换。
//
// 文件由接管流程在隔离旧主、晋升 PG、分配站点代次后写入，必须携带当前节点
// boot_id 与站点/代次/审批/到期信息；核心在每次判定时重新读取并复核，
// 防止「启动时通过、之后被撤销」或旧主复电后继续写入。
const (
	GateIngress  = "ingress"
	GateDispatch = "dispatch"
)

// BootIDEnv 允许部署脚本显式注入 boot_id（容器内 /proc 与宿主机不一致时使用）。
const BootIDEnv = "RCS_HA_BOOT_ID"

// GateReading 是一次门禁文件读取结果。
type GateReading struct {
	Name       string
	Approved   bool
	SiteID     string
	BootID     string
	Epoch      *uint64
	Actor      string
	Ticket     string
	Approvers  []string
	Scope      string
	ApprovedAt time.Time
	ExpiresAt  *time.Time
	Reason     string
	Err        error // 读取或解析失败（按未通过处理）
}

// gateDocument 是门禁文件 JSON 结构（20 §4.3/§14.3）；字段均为可选项，
// 未携带 approved 时以文件存在视为批准，但 boot_id 必须存在且匹配。
type gateDocument struct {
	Approved      *bool    `json:"approved"`
	SiteID        string   `json:"siteId"`
	BootID        string   `json:"bootId"`
	DispatchEpoch *uint64  `json:"dispatchEpoch"`
	SiteEpoch     *uint64  `json:"siteEpoch"`
	Actor         string   `json:"actor"`
	Operator      string   `json:"operator"`
	Ticket        string   `json:"ticket"`
	Approvers     []string `json:"approvers"`
	Scope         string   `json:"scope"`
	ApprovedAt    string   `json:"approvedAt"`
	ExpiresAt     string   `json:"expiresAt"`
	Reason        string   `json:"reason"`
}

// Checker 读取指定目录下的 HA 门禁文件，并在每次调用时复核 boot_id。
// 不做缓存：门禁文件很小，运行时复核要求优先于微小的读文件开销。
type Checker struct {
	dir    string
	bootID func() (string, error)
}

// NewChecker 构造门禁读取器；dir 为空时使用 /run/rcs-ha。
func NewChecker(dir string) *Checker {
	if strings.TrimSpace(dir) == "" {
		dir = "/run/rcs-ha"
	}
	return &Checker{dir: dir, bootID: CurrentBootID}
}

// SetBootIDFunc 覆盖 boot_id 来源（测试与容器环境）。
func (c *Checker) SetBootIDFunc(fn func() (string, error)) {
	if fn != nil {
		c.bootID = fn
	}
}

// Dir 返回门禁目录（状态查询与日志用）。
func (c *Checker) Dir() string { return c.dir }

// Read 读取指定门禁文件并解析；文件不存在视为未批准（Err 为空，Approved=false）。
// 读取成功但内容为空或不是合法 JSON 时返回 Err，且 Approved 恒为 false：
// 解析失败不能同时报“已批准 + error”，否则只读状态查询会泄漏成可用门禁。
func (c *Checker) Read(name string) GateReading {
	reading := GateReading{Name: name}
	path := filepath.Join(c.dir, name+".approved")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return reading
		}
		reading.Err = fmt.Errorf("读取门禁 %s 失败: %w", path, err)
		return reading
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		reading.Err = fmt.Errorf("门禁 %s 内容为空", path)
		return reading
	}
	// 兼容纯文本写法：首行即当前 boot_id（部署脚本最简单的写法）。
	if !strings.HasPrefix(trimmed, "{") {
		reading.Approved = true
		reading.BootID = strings.TrimSpace(strings.SplitN(trimmed, "\n", 2)[0])
		return reading
	}
	var doc gateDocument
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		reading.Err = fmt.Errorf("门禁 %s 不是合法 JSON: %w", path, err)
		return reading
	}
	reading.Approved = true
	if doc.Approved != nil && !*doc.Approved {
		reading.Approved = false
	}
	reading.SiteID = strings.TrimSpace(doc.SiteID)
	reading.BootID = strings.TrimSpace(doc.BootID)
	reading.Epoch = doc.DispatchEpoch
	if reading.Epoch == nil {
		reading.Epoch = doc.SiteEpoch
	}
	reading.Actor = strings.TrimSpace(doc.Actor)
	if reading.Actor == "" {
		reading.Actor = strings.TrimSpace(doc.Operator)
	}
	reading.Ticket = strings.TrimSpace(doc.Ticket)
	reading.Approvers = normalizeList(doc.Approvers)
	reading.Scope = strings.TrimSpace(doc.Scope)
	reading.Reason = doc.Reason
	if doc.ApprovedAt != "" {
		if ts, err := time.Parse(time.RFC3339, doc.ApprovedAt); err == nil {
			reading.ApprovedAt = ts
		}
	}
	if doc.ExpiresAt != "" {
		if ts, err := time.Parse(time.RFC3339, doc.ExpiresAt); err == nil {
			reading.ExpiresAt = &ts
		}
	}
	return reading
}

// Check 复核门禁（20 §4.3 规则 2/4）：文件存在、显式批准、站点一致、
// boot_id 与当前进程一致、未过授权到期时间、代次（若声明）与站点当前代次一致。
// siteID 为空表示不核对站点；expectedEpoch 为 nil 表示调用方尚未解析代次，跳过比对。
func (c *Checker) Check(name, siteID string, expectedEpoch *uint64) (GateReading, error) {
	reading := c.Read(name)
	if reading.Err != nil {
		return reading, Deny(CodeGateUnavailable, "%v", reading.Err)
	}
	if !reading.Approved {
		detail := "门禁未批准"
		if reading.Reason != "" {
			detail = "门禁未批准：" + reading.Reason
		}
		return reading, Deny(CodeGateDenied, "%s", detail)
	}
	// 20 §4.3：门禁文件权限仅 root 与核心运行用户可读写，过宽视为不可信。
	if info, statErr := os.Stat(filepath.Join(c.dir, name+".approved")); statErr == nil &&
		info.Mode().Perm()&0o077 != 0 {
		return reading, Deny(CodeGatePermission,
			"门禁文件权限 %04o 过宽，应为 0600", info.Mode().Perm())
	}
	if siteID != "" && reading.SiteID != "" && reading.SiteID != siteID {
		return reading, Deny(CodeGateSiteMismatch,
			"门禁站点 %s 与当前站点 %s 不符", reading.SiteID, siteID)
	}
	if reading.ExpiresAt != nil && !reading.ExpiresAt.After(time.Now().UTC()) {
		return reading, Deny(CodeGateExpired,
			"门禁已于 %s 到期", reading.ExpiresAt.Format(time.RFC3339))
	}
	current, err := c.bootID()
	if err != nil {
		return reading, Deny(CodeGateUnavailable, "无法读取当前 boot_id: %v", err)
	}
	if strings.TrimSpace(current) == "" {
		return reading, Deny(CodeGateUnavailable, "当前 boot_id 为空，无法复核门禁")
	}
	if reading.BootID == "" {
		return reading, Deny(CodeGateBootMismatch, "门禁未携带 boot_id，无法确认当前启动")
	}
	if reading.BootID != strings.TrimSpace(current) {
		return reading, Deny(CodeGateBootMismatch,
			"门禁 boot_id %s 与当前 %s 不符", reading.BootID, strings.TrimSpace(current))
	}
	if reading.Epoch != nil && expectedEpoch != nil && *reading.Epoch != *expectedEpoch {
		return reading, Deny(CodeGateEpochMismatch,
			"门禁代次 %d 与站点当前代次 %d 不符", *reading.Epoch, *expectedEpoch)
	}
	return reading, nil
}

// CheckOK 是 Check 的布尔封装，供启动阶段判断门禁是否就绪。
func (c *Checker) CheckOK(name, siteID string, expectedEpoch *uint64) bool {
	_, err := c.Check(name, siteID, expectedEpoch)
	return err == nil
}

// EpochOf 返回门禁声明的站点代次；未声明返回 nil。供接入进程在请求上下文
// 中携带 dispatchEpoch（rcs-api 入站、设备适配器上报）。
func (c *Checker) EpochOf(name string) *uint64 {
	reading := c.Read(name)
	if reading.Err != nil || !reading.Approved {
		return nil
	}
	if reading.Epoch == nil {
		return nil
	}
	v := *reading.Epoch
	return &v
}

// Status 返回两个门禁的读取快照（运维状态展示用，不做放行判定）。
func (c *Checker) Status() map[string]GateReading {
	return map[string]GateReading{
		GateIngress:  c.Read(GateIngress),
		GateDispatch: c.Read(GateDispatch),
	}
}

// CurrentBootID 读取本机启动标识：优先环境变量（容器显式注入），其次内核
// /proc/sys/kernel/random/boot_id。普通重启不改变站点代次。
func CurrentBootID() (string, error) {
	if v := strings.TrimSpace(os.Getenv(BootIDEnv)); v != "" {
		return v, nil
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// EpochSource 是解析当前代次的函数；接入进程据此在请求上下文中携带。
type EpochSource func() *uint64

// NewGateEpochSource 构造从门禁文件读取代次的来源（未批准或未声明返回 nil）。
func NewGateEpochSource(dir, gate string) EpochSource {
	checker := NewChecker(dir)
	return func() *uint64 { return checker.EpochOf(gate) }
}
