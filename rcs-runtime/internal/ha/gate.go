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

// HA 门禁文件名（06 §1：统一使用 /run/rcs-ha 管理运行状态）：
//   - ingress.approved 放行 WMS 入口的新受理与控制写；
//   - dispatch.approved 放行设备发令、调度提交与 Outbox 投递。
//
// 门禁由站点接管流程在隔离旧主、晋升 PG、推进站点代次后写入；文件必须携带
// 当前节点的 boot_id，核心在每次判定时重新读取并与本进程启动的 boot_id 比对，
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
	BootID     string
	Epoch      *uint64
	ApprovedAt time.Time
	Reason     string
	Err        error // 读取或解析失败（按未通过处理）
}

// gateDocument 是门禁文件 JSON 结构；未携带 approved 字段时以文件存在视为批准。
type gateDocument struct {
	Approved      *bool   `json:"approved"`
	BootID        string  `json:"bootId"`
	DispatchEpoch *uint64 `json:"dispatchEpoch"`
	ApprovedAt    string  `json:"approvedAt"`
	Reason        string  `json:"reason"`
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
	reading.Approved = true
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		reading.Err = fmt.Errorf("门禁 %s 内容为空", path)
		return reading
	}
	// 兼容纯文本写法：首行即当前 boot_id（部署脚本最简单的写法）。
	if !strings.HasPrefix(trimmed, "{") {
		reading.BootID = strings.TrimSpace(strings.SplitN(trimmed, "\n", 2)[0])
		return reading
	}
	var doc gateDocument
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		reading.Err = fmt.Errorf("门禁 %s 不是合法 JSON: %w", path, err)
		return reading
	}
	if doc.Approved != nil && !*doc.Approved {
		reading.Approved = false
	}
	reading.BootID = strings.TrimSpace(doc.BootID)
	reading.Epoch = doc.DispatchEpoch
	reading.Reason = doc.Reason
	if doc.ApprovedAt != "" {
		if ts, err := time.Parse(time.RFC3339, doc.ApprovedAt); err == nil {
			reading.ApprovedAt = ts
		}
	}
	return reading
}

// Check 复核门禁：文件存在、显式批准、boot_id 与当前进程一致、代次（若声明）
// 与站点当前代次一致。expectedEpoch 为 0 表示调用方尚未解析代次，跳过代次比对。
func (c *Checker) Check(name string, expectedEpoch uint64) (GateReading, error) {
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
	if reading.Epoch != nil && expectedEpoch != 0 && *reading.Epoch != expectedEpoch {
		return reading, Deny(CodeGateEpochMismatch,
			"门禁代次 %d 与站点当前代次 %d 不符", *reading.Epoch, expectedEpoch)
	}
	return reading, nil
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

// CurrentBootID 读取本机启动标识：优先环境变量（容器显式注入），其次内核
// /proc/sys/kernel/random/boot_id。普通重启不会改变 boot_id 之外的代次语义，
// 代次只在 PG 晋升或时间线变化时分配（见 core.EnsureSiteEpoch）。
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
