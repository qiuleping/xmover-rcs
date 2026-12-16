-- core 域 0011：操作审计与运维查询（D17 身份、审计与可观测性）。
-- 审计记录按站点/请求 ID/操作者/动作/结果可查询，越权调用也落审计（可按 ID 追查）。
-- result 取值：ok / denied / error:<业务码>；detail 仅存有限补充信息，禁止令牌或凭据。
CREATE TABLE rcs_core.audit_log (
    audit_id     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id      text NOT NULL,
    request_id   text NOT NULL,
    principal_id text NOT NULL,
    action       text NOT NULL,
    object_key   text NOT NULL,
    result       text NOT NULL,
    detail       jsonb NOT NULL DEFAULT '{}',
    occurred_at  timestamptz NOT NULL DEFAULT now()
);

-- 运维审计查询常用路径：按请求 ID 精确追查、按操作者/动作/时间范围审计。
CREATE INDEX audit_site_req_idx ON rcs_core.audit_log (site_id, request_id);
CREATE INDEX audit_site_principal_idx ON rcs_core.audit_log (site_id, principal_id);
CREATE INDEX audit_site_action_idx ON rcs_core.audit_log (site_id, action, occurred_at DESC);
