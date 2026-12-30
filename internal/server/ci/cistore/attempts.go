package cistore

// AttemptExecutorSQL 是 attempt 的执行者名称的 SQL 表达式（attempts a LEFT JOIN runners r ON r.id=a.runner_id）：
// 取 Runner 的名称，Runner 删除后回退到 attempts.runner_name。
const AttemptExecutorSQL = `coalesce(r.name, a.runner_name, '')`
