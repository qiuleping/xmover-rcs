-- 站点数据库初始化：为执行域与制品域建立独立数据库角色（最小权限）。
-- 由 DBA 以超级用户执行一次；角色密码按站点登记替换。迁移由应用执行器完成，
-- 本脚本只负责角色与授权，可在迁移前后重复执行（幂等）。
DO $$
BEGIN
   IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rcs_core') THEN
      CREATE ROLE rcs_core LOGIN PASSWORD 'replace-me-core';
   END IF;
   IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rcs_map') THEN
      CREATE ROLE rcs_map LOGIN PASSWORD 'replace-me-map';
   END IF;
END $$;

GRANT USAGE ON SCHEMA rcs_core TO rcs_core;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA rcs_core TO rcs_core;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA rcs_core TO rcs_core;
ALTER DEFAULT PRIVILEGES IN SCHEMA rcs_core GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rcs_core;
ALTER DEFAULT PRIVILEGES IN SCHEMA rcs_core GRANT USAGE ON SEQUENCES TO rcs_core;

GRANT USAGE ON SCHEMA rcs_map TO rcs_map;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA rcs_map TO rcs_map;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA rcs_map TO rcs_map;
ALTER DEFAULT PRIVILEGES IN SCHEMA rcs_map GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rcs_map;
