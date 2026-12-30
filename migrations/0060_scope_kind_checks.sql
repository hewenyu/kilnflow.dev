-- 为 variables 与 secrets 表的 scope_kind 补齐 CHECK 约束，取值与 internal/server/store/states.go 保持一致。

ALTER TABLE variables
  ADD CONSTRAINT variables_scope_kind_check
    CHECK (scope_kind IN ('owner', 'repo', 'environment'));

ALTER TABLE secrets
  ADD CONSTRAINT secrets_scope_kind_check
    CHECK (scope_kind IN ('owner', 'repo', 'environment'));
