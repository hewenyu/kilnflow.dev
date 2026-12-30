-- 为云账号与弹性模板增加配置版本号，防止建机意图与配置变更竞争及跨阶段陈旧客户端缓存。

ALTER TABLE cloud_providers
  ADD COLUMN config_revision bigint NOT NULL DEFAULT 1;

ALTER TABLE cloud_templates
  ADD COLUMN config_revision bigint NOT NULL DEFAULT 1;
