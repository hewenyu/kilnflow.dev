# Agent Note: 同 key 合并用一把事务锁，不按 action key 分别加锁

Status: implemented

## Problem

就绪判定先查 `action_cache`，再查同 `action_key` 且处于 `pending`/`running` 的 job。两个 run 的事务只锁各自的 run 和 job，这两次查询之间没有共同的锁。两个可缓存、action key 相同的 job 同时就绪时，两边都看不到对方，于是都进入 `pending`，同 key 合并失效。并发推进时多数轮次两个 job 都可领取。

## Decision

缓存命中、跟随判定和写 `action_cache` 都在事务级 advisory lock `action-key-merge` 下进行。这把锁排在并发组锁、run 行锁、job 行锁之后。一个 `AdvanceRun` 事务会就绪多个不同 action key 的 job，而且缓存命中后同一事务里还会就绪后续 job，事先无法按固定顺序拿到每个 key 的锁。

## Alternatives considered

- **每个 action key 一把锁，按 key 排序后获取。** 落选：同一事务里后续才算出的 key 可能排在已持有的 key 之前，按发现顺序加锁会死锁。
- **给 `pending`/`running` 的可合并 job 加部分唯一索引。** 落选：可合并条件在 `spec` 和 `force_execute` 上，唯一索引表达不了完整规则；第二个事务还要把唯一冲突改成跟随，写缓存与命中缓存仍然对不上。

## Consequences

同 key 的就绪判定和写缓存互相排斥，不同 key 的判定也排在同一把锁上。自托管 CI 的就绪判定不是领取热路径，这个代价可以接受。回归测试是 `TestReadiness_FollowSameKeyConcurrent`。
