# PostgreSQL 共享表对照

固定基线 `c64d47b`，候选 `05d2a7f`。Apple M2，macOS 27.3 arm64，Go 1.26.4，`GOMAXPROCS=8 GOGC=100 GOWORK=off`。PostgreSQL 17.12 独立实例、Unix socket、pgx stdlib 单连接，开启 fsync、synchronous_commit 和 track_io_timing。用非超级用户、无 BYPASSRLS 的数据库所有者跑性能，候选数据表启用 FORCE ROW LEVEL SECURITY，功能测试另使用无 DDL 权限的普通角色。

本次复用[前一轮的场景和采样口径](2026-12-27-store-postgres.md)。每进程用真实 Session.Prompt 提交一张合成 PNG 和 128 KiB 文本，热聊 20 次，模型失败后重试 8 次，冷开 10 次，再创建和删除 8 组共享与独立分支。最后追加 80 批、每批 128 个节点，读取 12 次 256 层祖先链并删除整个 Rollout。模型在进程内返回固定回复。900k 含图和跨 Workspace 负载在 Astral 侧单独验收。

每版本交替运行 5 个独立进程，各用新数据库，基线和候选执行相同的请求序列。耗时排除每次操作前后的 GC 和指标查询。表中为合并各进程后的最近秩分位数，首轮与最终删除仅 5 个样本，p95 等于最大值。每个进程的磁盘 IO 来自 macOS 对进程归属的增量，数据库侧含后端、后台写入、WAL 写入和检查点进程，异步落盘可能在窗口外。关系占用、WAL 产生量与进程写入分别统计。

## 结果

[各批原始汇总](2026-12-28-store-shared-postgres.tsv)中，`ref`、`now` 分别表示旧版和新版 PostgreSQL，`sql_ref`、`sql_now` 是 SQLite。下表取最后一次 PostgreSQL 对照 `stable`。每项均为旧版 → 新版，CPU、分配和交换次数为单次操作均值。用量和时间均来自本机，不能据此推断跨机时延。

| 操作 | 墙钟 p50 ms | p95 ms | 应用 CPU ms | PG CPU ms | 分配 KB | 交换次数 |
| --- | --- | --- | --- | --- | --- | --- |
| 含图首轮 | 129.40 → 132.33 | 133.26 → 132.62 | 130.91 → 132.23 | 10.45 → 11.49 | 38,296 → 37,710 | 51 → 29 |
| 热聊 | 2.18 → 2.16 | 2.98 → 3.34 | 1.94 → 1.69 | 0.92 → 1.03 | 1,586 → 1,607 | 32 → 15 |
| 失败重试 | 4.08 → 4.04 | 4.46 → 4.33 | 2.85 → 2.56 | 1.03 → 1.15 | 2,133 → 2,159 | 44.12 → 21.12 |
| 冷开 | 13.51 → 13.64 | 14.06 → 14.05 | 14.33 → 14.50 | 0.77 → 0.83 | 5,702 → 5,704 | 7.2 → 5.2 |
| 分叉一组 | 2.08 → 2.22 | 3.30 → 3.17 | 0.41 → 0.38 | 2.00 → 2.07 | 64.7 → 74.2 | 18.5 → 15.62 |
| 删除一组 | 1.26 → 1.40 | 2.01 → 2.44 | 0.45 → 0.41 | 1.09 → 1.28 | 103.2 → 104.4 | 18.88 → 15.88 |
| 追加 128 个节点 | 5.24 → 5.08 | 5.58 → 5.31 | 2.37 → 2.32 | 3.09 → 2.93 | 1,955 → 1,954 | 5 → 2 |
| 读取 256 层祖先 | 2.89 → 3.10 | 3.09 → 3.27 | 2.18 → 2.25 | 0.99 → 1.19 | 1,167 → 1,168 | 3 → 2 |
| 删除 Rollout | 6.59 → 6.95 | 6.77 → 6.99 | 0.26 → 0.25 | 6.27 → 6.51 | 4.9 → 6.0 | 13 → 10 |

`scope` 是提交前对照，候选可执行文件 SHA-256 为 `805be34e80def764553118280f277bbd10aee5544bba028af2fc00210cebf8d5`。随后把只有测试使用的 read 方法移到测试文件并补审批测试。提交后重建的程序 SHA-256 为 `fe2e251f16a5f9481ca2782b9dd500f40ef49ec1f8a69a4184b053bf53f339cc`，对照程序为 `05ab6595a187de84d9c2e996f530766b4d1a3e90df0a70c420fd1c534f61b68a`。两份候选程序中 120 个 PostgreSQL 符号名称和大小一致。

`matched`、`repeat` 与其他工作树的大量 race 测试并行，`stable` 时仍有一个 Harness 测试进程占用 CPU。四批分别保留，未合并慢样本。热聊 p50 在这四批分别为 2.01 → 1.97、5.65 → 6.02、4.12 → 3.89、2.18 → 2.16 ms。热聊的往返减少在各批次均成立，尾延迟有波动。祖先页与删枝在相对安静的两批仍比旧版多消耗约 0.1–0.2 ms 数据库 CPU。

SQLite 的存储代码和已发布迁移完全未改。`repeat` 中热聊 p50/p95 为 2.72/3.42 → 2.68/3.77 ms，冷开为 13.19/13.80 → 13.20/13.99 ms，批写为 6.36/8.76 → 6.24/8.51 ms。批写后的主文件与 WAL 均为 10,727,424 B 和 4,379,592 B。热聊平均分配为 1,565,677 → 1,565,986 B，批写后 GC 活跃堆 2.76 → 2.77 MB，进程峰值 RSS 41.42 → 41.71 MB。并发负载较高时部分尾延迟差异更大。

## 定位和取舍

- **往返和一致性。** 用 pgx 的 `Batch.BeginTx` 把开启事务、设置事务局部作用域和首个查询放进同一批。正常提交仍先锁定 Rollout，再用一条独立的 READ COMMITTED 语句读取版本和回执。触及的 Pending ID 在锁后批量预读。验证完成后把所有写操作、引用计数变化和 COMMIT 一起发送。读取保留 REPEATABLE READ 快照，避免在补正文前被并发删除。热聊平均发送字节 15,257 → 18,428，接收 5,421 → 6,168。作用域参数与小型投影增加了传输，节省的是等待次数。
- **祖先定位。** 第一次共享表实测在新建库上为 445.7 ms p50。用 auto_explain 记录实际计划后发现，递归内层选了保留 `namespace_key, rollout` 前缀的其他索引，每一层又要过滤约 10,166 条记录才能匹配 ID。一页命中约 66.6 万个共享缓冲块。单纯重新规划仍有类似慢样本。改为在同一作用域内沿主键顺序寻找第一个不小于目标 ID 的候选，再严格验证相等、父子顺序和投影。分叉复制也沿同一路径查找。复验中一页为 3.10 ms，仍有上表所列的额外成本。没有增加一份祖先路径缓存。
- **批写。** 首版每批发送 137,969 B，应用分配 2.15 MB。用较短的 8 批复现并开启分配采样，`persist` 的 12.97 MiB 累计分配中 7.13 MiB 位于最终发送路径，pgx 的 Bind 编码与缓冲区扩容占用了较大部分。auto_explain 还记录到连续消息逐条发出相同的待审批清理。现在合并连续清理，遇到新的审批请求再允许下一次清理。最终每批发送 117,736 B，分配 1.95 MB。只给非空 reference 建局部索引，去掉与已有序号唯一键重叠的历史索引。极稀疏的纯历史查询可能需要多过滤操作记录，尚未测量这种分布。
- **为什么使用 32 字节的 namespace_key。** 输入是宿主已有的任意稳定命名空间，Core 和 Host 可以独立由同一 UTF-8 字节序列计算完整 SHA-256。二进制摘要占 32 字节，不需要保存 64 字节十六进制文本作为索引键。BIGINT 只占 8 字节，但任意命名空间到顺序 ID 需要持久映射、并发分配及独立恢复约束。UUID 占 16 字节，直接使用需要限制宿主命名空间格式，另行分配则仍需映射。保留完整摘要避免在这里再维护一套映射或截断约定。代价是复合索引更宽。此次没有同时实测 BIGINT 和 UUID 方案，不能断言选用的键最快。隔离依靠复合约束、查询条件、行安全策略和宿主授权。
- **目录读。** 目录查询直接读取头时间、当前配置的模型选择、运行和审批事实。大字段仍借用所属记录的哈希。在测试里删除系统提示词和末条大消息的正文后，完整记录读取失败，目录仍能读取。删除目录所需的错误正文后，只有对应行报告错误。

## 存储与内存

两版首轮均为 2 份大字段和 4 个引用，热聊和重试后数量不变。8 组分叉后为 2 份、20 个引用，删除分叉后恢复 2 份、4 个引用，清空后均为零。不同命名空间即使正文完全相同也保留自己的副本。

`stable` 热聊后 GC 活跃堆为 3.33 → 3.34 MB，追加 10,240 个节点后为 2.85 → 2.84 MB。应用峰值 RSS 为 38.08 → 37.39 MB，PostgreSQL 客户端后端进程的最大采样 RSS 为 58.23 → 63.85 MB，包含共享页。两者不能直接相加。各阶段完整数据见 TSV。

追加后总关系文件从 19,505,152 B 增至 21,159,936 B，增加约 8.5%。同一阶段的累计 WAL 为 22,355,144 → 23,146,120 B，增加约 3.5%。这些数字包含表与索引中的作用域键和目录投影。此处只测一个命名空间，多 Workspace 还要考虑不再为每个命名空间重复建表的收益。

80 批追加窗口内，系统归属到 PostgreSQL 进程的写入从 21,368,013 B 增至 30,392,320 B。检查单步样本，五次候选均在第 73 批跳升约 8 MiB。为检查采样边界，另各跑一次 120 批，同时在计时区间外记录 `pg_relation_size`。旧版第 81 批的 entries 主文件从 8,364,032 增至 8,454,144 B，新版第 73 批从 8,347,648 增至 8,454,144 B。两版都在跨过 8 MiB 的这一次记录了 8,650,752 B 写入。120 批累计归属写入 40,435,712 → 41,369,600 B，差约 2.3%。该现象解释了短窗口差异的一部分，不能推算长期设备写放大。

## 复现

在仓库根目录执行，使用本机 PostgreSQL 17 临时集群，脚本只在该集群创建和清理测试库。Mac 的 SDK 路径按本机安装调整。

```sh
set -eu
export GOWORK=off GOMAXPROCS=8 GOGC=100
export SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.sdk
OUT=$(mktemp -d /tmp/astral-store.XXXXXXXX)
export PGHOST="$OUT" PGPORT=54394 PGDATABASE=postgres
mkdir "$OUT/refsrc" "$OUT/nowsrc"
git archive c64d47b | tar x -C "$OUT/refsrc"
git archive 05d2a7f | tar x -C "$OUT/nowsrc"
initdb -A trust --locale=C --encoding=UTF8 -D "$OUT/data"
pg_ctl -D "$OUT/data" -l "$OUT/server.log" \
  -o "-k $OUT -p $PGPORT -c listen_addresses='' -c track_io_timing=on" start
psql -v ON_ERROR_STOP=1 -c 'CREATE ROLE metrics LOGIN' -c 'GRANT pg_monitor TO metrics'
SRC=store/postgres/testdata/measure
for v in ref now; do
  (cd "$OUT/${v}src" && go build -o "$OUT/$v" "$SRC/main.go" "$SRC/postgres.go")
  (cd "$OUT/${v}src" && go build -o "$OUT/sql_$v" "$SRC/main.go")
done
for family in pg sql; do
  for i in 1 2 3 4 5; do
    set -- ref now
    if [ $((i%2)) -eq 0 ]; then set -- now ref; fi
    for b in "$@"; do
      if [ "$family" = pg ]; then
        db="run_${b}${i}"
        createdb -O metrics "$db"
        ASTRAL_TEST_POSTGRES="host=$OUT port=$PGPORT dbname=$db user=metrics sslmode=disable" \
          "$OUT/$b" > "$OUT/final.$b$i"
        dropdb "$db"
      else
        "$OUT/sql_$b" > "$OUT/final.sql_$b$i"
      fi
    done
  done
done
python3 "$SRC/summary.py" "$OUT" ref now sql_ref sql_now
ASTRAL_TEST_POSTGRES="host=$OUT port=$PGPORT dbname=postgres sslmode=disable" \
  go test -mod=readonly -race -count=1 -timeout 5m ./...
pg_ctl -D "$OUT/data" stop
```

故障验证包含并发首次提交、相同 ID 和相同正文的两个命名空间、共享与独立分叉、最后引用回收竞争、单连接池锁等待取消、提交批次发出后中断测试 socket 并重放相同提交、审批状态变化以及已有进程中断恢复测试。单独运行 `go test -race -count=5 ./store/postgres -run InterruptedBatch` 可重复验证响应丢失与连接复用。
