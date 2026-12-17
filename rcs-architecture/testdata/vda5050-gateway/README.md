# VDA 5050 网关联调报文

[适配方案与完整验收矩阵](../../19VDA5050网关适配方案.md) · [机器可读清单](manifest.json)

这些 JSON 使用合成车辆身份、点位、地图、工位和载荷，供离线解码、序列校验或隔离仿真。清单中的 `topic`、`qos`、`retain` 是测试输入。时间固定，回放若启用新鲜度校验，使用可注入时钟。实车发布须使用其经确认的配置、授权、地图和设备状态。

| 用例 | 报文 | 观察点 |
| --- | --- | --- |
| VG-01 | [XQE201 取货 Order](xqe201-order.json) | `endnode`、点动作和对象型 `station/container` 参数 |
| VG-02 | [XQE201CE 充电 Order](xqe201ce-order.json) | 目的节点 `startCharging` |
| VG-03 | [XNA151 货架卸货 Order](xna151-order.json) | `drop` 与货架检测参数 |
| VG-04 | [XS1 充电 Order](xs1-order.json) | `XS1` 车族主题和目标动作 |
| VG-05 | [XNA 取消 InstantAction](xmover-xna151-cancel.json) | 单数主题、`HARD`、`STOP_AT_NEXT_NODE` 以及停止证据 |
| VG-06 | [XQE201CE 结束握手 InstantAction](xmover-xqe201ce-finish-response.json) | 历史 `serialNum` 及字符串数组 `target`。元素含义待确认 |
| VG-07、VG-08 | [2.1.0 初始 Order](vda210-order.json) · [续段](vda210-order-update.json) | 先停 B，再从 B 的原序号续至 C |
| VG-09 | [3.0.1 初始 Order](vda301-order.json) | 节点与边按序号衔接，未释放尾段不能通行 |
| VG-10、VG-11 | [2.1.0 状态请求](vda210-instant-state-request.json) · [3.0.1 状态请求](vda301-instant-state-request.json) | 复数主题，根 `actions[]`，按对应版本观察状态及动作回执 |

XMover 样例用于识别日志形状和验证编码。它们删减了部分机构、视觉与现场扩展动作，`orderUpdateId=1` 对应观察到的报文形状。夹具显式配置起始状态或仅做协议校验。真实首单规则及机构动作组合在逐车型验收时确认。

11 份报文已完成离线 JSON 结构、主题、参数类型和适用的续段关系检查。VG-07 至 VG-11 已通过对应发布版的 JSON Schema 及时间格式校验。 [2.1.0 schemas](https://github.com/VDA5050/VDA5050/tree/2.1.0/json_schemas) · [3.0.1 order](https://raw.githubusercontent.com/VDA5050/VDA5050/3.0.1/json_schemas/order.schema) · [3.0.1 instantActions](https://raw.githubusercontent.com/VDA5050/VDA5050/3.0.1/json_schemas/instantActions.schema)
