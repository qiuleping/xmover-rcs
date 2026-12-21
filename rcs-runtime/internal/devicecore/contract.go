// Package devicecore 提供设备适配器与核心共用的设备契约基础设施：适配器侧
// DeviceEvents 上报客户端，以及订单契约兼容窗口的站点开关（observe/enforce）。
package devicecore

import (
	"fmt"
	"strings"
)

// OrderContractMode 是订单契约兼容窗口的站点开关（23Q0 §3）。
//
//	observe（默认）：记录“本应拒绝/本应转对账”的证据不足判定，业务处置保持旧行为；
//	enforce：证据不足即冻结对账或拒绝下发。
//
// 协议层的订单成功判定不随该开关放宽——证据不足一律 EXECUTION_UNKNOWN 是契约层
// 的无条件收紧（23Q0 §2.1），开关只影响业务处置语义。
type OrderContractMode string

const (
	// OrderContractObserve 是默认模式。
	OrderContractObserve OrderContractMode = "observe"
	// OrderContractEnforce 是按新语义拒绝/冻结的模式。
	OrderContractEnforce OrderContractMode = "enforce"
)

// ParseOrderContractMode 解析站点开关；空值取默认 observe，非法取值报错。
// 核心与各适配器共用这一份解析，避免两处默认值漂移。
func ParseOrderContractMode(raw string) (OrderContractMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(OrderContractObserve):
		return OrderContractObserve, nil
	case string(OrderContractEnforce):
		return OrderContractEnforce, nil
	default:
		return "", fmt.Errorf("RCS_ORDER_CONTRACT_MODE=%q 非法，取值 observe 或 enforce", raw)
	}
}
