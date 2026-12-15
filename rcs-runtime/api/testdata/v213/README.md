# V2.13 契约基线样例

D01 契约基线的一部分。文件均为合法 JSON，字段与报文依据 `rcs-architecture/00中力RCS与外部系统对接协议V2.13.md`、`09WMS对接架构与V2.13映射.md` 和 `00布局结果接收接口.md`。原始文档示例存在转义、缺逗号与行尾注释等排版问题，本目录为联调用的规范化样例。

## 入站路由（WMS → RCS，均 POST）

| 路由 | 请求 | 响应 | 说明 |
| --- | --- | --- | --- |
| `/ep/rcs/v2.0/task` | task_publish_req.json | task_publish_resp.json | 发布任务。`Data.Tasks` 为有序动作（示例 `load → wait → unload`），内部调用一次 `SubmitTask`。 |
| `/ep/rcs/v2.0/task/cancel` | task_cancel_req.json | task_cancel_resp.json | 取消，仅 `wait` 任务，内部 `ControlTask(CANCEL, WAIT_ONLY)`。 |
| `/ep/rcs/v2.0/task/status` | task_status_req.json | task_status_resp.json | 状态查询，响应 `Data` 返回状态投影。 |
| `/ep/rcs/v2.0/task/priority` | task_priority_req.json | task_priority_resp.json | 可选，仅 `wait` 任务调整优先级。 |
| `/ep/rcs/v2.0/task/clear` | task_clear_req.json | task_clear_resp.json | 可选、受控启用，仅终态任务 `ARCHIVE`。 |

## 固定回调路由（RCS → WMS）

| 路由 | 请求 | 响应 | 说明 |
| --- | --- | --- | --- |
| `/external/v2.0/task/status` | callback_task_status_req.json | callback_task_status_resp.json | 任务状态反馈，`ReqId` 为事件稳定标识，重投保持原值。 |
| `/external/v2.0/resource/ctrl` | callback_resource_ctrl_req.json | callback_resource_ctrl_resp.json | 可选库位资源控制，`ResType: location`，`Action` 取 `free/occupied/lock/release`。 |

## 布局接收

| 路由 | 请求 | 响应 | 说明 |
| --- | --- | --- | --- |
| `POST /api/v1/warehouse/layouts/generate` | layout_generate_req.json | layout_generate_resp.json | 请求体为布局生成原响应的 `data` 对象（不再包一层 `code/msg`）。示例中 `points`、`lines`、`storageLocations` 数组为节选，实际推送必须带完整数据。 |

## 说明

- 响应统一信封：`IsSuccess`、`ReqId`、`ErrorCode`、`Message`、`Data`。协议原文样例中响应 `ReqId` 为空串，按 09 §2「响应回显原值」取请求原值。
- 时间格式兼容协议样例的空格分隔与 ISO 风格两种写法，均无时区，解析按站点约定时区。
- `Station + Layer` 为外部库位别名，由 `rcs-map` 按来源映射为内部 `stationPointId`。
