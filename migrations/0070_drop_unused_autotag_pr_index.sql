-- 移除零调用的 autotag.ForPR 专用索引。
DROP INDEX IF EXISTS auto_tags_repo_pr;
