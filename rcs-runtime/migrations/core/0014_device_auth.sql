-- Q04 设备会话绑定调用方传输身份：会话登记时记录对端证书身份（principal 与角色），
-- 发令/回执/状态上报按设备归属核验调用方身份，实现"同站点错误设备组"拒绝
-- （08契约 §1 核心按方法、站点、调用服务和设备分组核验访问范围）。
ALTER TABLE rcs_core.device_sessions
  ADD COLUMN peer_principal text,
  ADD COLUMN peer_role text;
