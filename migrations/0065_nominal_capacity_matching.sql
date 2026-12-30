-- 独占弹性模板支持按标称套餐规格匹配容量（仅 max_jobs = 1 允许启用）。
ALTER TABLE cloud_templates
    ADD COLUMN nominal_capacity BOOLEAN NOT NULL DEFAULT false,
    ADD CONSTRAINT cloud_templates_nominal_capacity_exclusive_chk
        CHECK (NOT nominal_capacity OR max_jobs = 1);
