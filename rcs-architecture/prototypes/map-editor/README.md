# XMOVER 地图编辑器参考原型

双击 [index.html](index.html) 即可打开原版编辑器。首次进入会载入一张示例地图，包含双向路段、单向路段、曲线、库位、充电点和区域。关闭编辑器后可从启动页重新打开。运行只需桌面浏览器。

## 原版依据

`source/` 下的 HTML、CSS 和 JavaScript 逐字节取自本机 WSL 仓库 `/home/zl/workspace/src/xmover-simulator` 的 `e22f5d7:src/rest-server-go/web/`。本机仿真工作区里的 `app.js` 与该提交不同。本原型固定采用该提交中包含完整地图编辑器的脚本。

原型入口保留原弹窗 DOM、Canvas 样式、工具栏、属性编辑和事件实现。仿真控制台的 DOM 留给原脚本初始化，入口隐藏。独立启动与本地数据适配在 `launch.js` 和 `prototype.js`。保存写入当前页面的浏览器本地存储，导出生成编辑器 JSON，导入可用原型或仿真器导出的编辑器 JSON。浏览器禁用存储时仍可编辑并导出。现场地图组转换、仿真控制和设备接口需要原仿真服务。

## 设计和开发参考

| 对照项 | 原版位置 | RCS 实现依据 |
| --- | --- | --- |
| Canvas 布局、图层开关、绘图工具和属性栏 | [index.html](source/index.html) 的 `#mapPreview`、[app.css](source/app.css) 的 `.map-stage` | 在 Vue 工作台中对照操作顺序、控件摆位和画布反馈。 |
| 路线捕捉、拆分、框选、撤销重做 | [app.js](source/app.js) 的 `lineSnapAtWorld`、`splitMapLineAt`、`undoMap`、`redoMap` | 对照原版手势及编辑行为，使用 RCS 有向边和物理资源模型落地。 |
| 路径预览、问题定位、导入导出 | [app.js](source/app.js) 的 `shortestMapPath`、`checkConnectivity`、`checkHeadings`、`checkStorage`、`importMapFile`、`exportMap` | 静态拓扑参考原型。车型通行校验、跨图连接、草稿修订和生产发布以 [RCS 地图编辑器设计](../../18地图编辑器设计.md) 为准。 |

## 复核用例

| 用例 | 步骤 | 预期 |
| --- | --- | --- |
| P01 打开原版地图 | 直接打开入口。开启坐标及方向图层并旋转画布。 | 原版弹窗出现，图层及旋转生效。 |
| P02 有向路径 | 在最短路径面板分别计算 `N01 → N03` 和 `N03 → N01`。 | 正向经 N02，反向不可达。 |
| P03 编辑与恢复 | 在路网空白处画点，使用撤销及重做，点击保存并刷新页面。 | 点可撤销和重做，刷新后加载已保存地图。 |
| P04 文件和检查 | 导出编辑器 JSON，用文件选择器导入一份带点线的编辑器 JSON，执行连通、朝向和库区检查。 | 导出携带地图 ID 和点线，导入替换当前编辑内容，三项检查更新原版反馈区。 |

已用本机 Edge 验证原版弹窗、有向路径、画点、撤销、重做、保存后刷新、编辑器 JSON 的导入与导出内容、三项检查按钮。
