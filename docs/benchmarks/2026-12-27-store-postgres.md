# SQLite 回归对照与 PostgreSQL 17 存储实测

> 本页记录早期独立 schema 的测量。共享表版的性能与复现步骤见[后续对照](2026-12-28-store-shared-postgres.md)。

本次测量针对 [Astral #143](https://github.com/oines/astral/issues/143) 的存储变更。Core 基线为 `31be9f78b91c206d5211c0edabd4d6c523781d27`，候选为 `afb9f5fa2fb5d5e99336b8daf50eed9226c78168`。测量程序和专项测试见 `34d06f9`，单独的冷开 CPU profile 入口见 `95a1c03`。没有改动模型调用、请求冻结、SQLite 编解码器或已发布迁移。

[分阶段数据表](2026-12-27-store-postgres.tsv) 包括三个版本组合的全部阶段。每个组合启动 5 个独立进程，按正反顺序交替执行。机器为 macOS 27.3 arm64，Go 1.26.4，`GOMAXPROCS=8`，`GOGC=100`。PostgreSQL 17.12 使用本机独立集群、Unix socket、pgx stdlib 单连接，`fsync`、`synchronous_commit`、`track_io_timing` 均开启。

## 场景

1. 用确定性伪随机像素生成 256 × 256 PNG，附加 128 KiB 文本，通过真实 Core Session.Prompt 提交。模型在进程中返回固定短回复，估算器按测试消息数计算。此项专门分离数据库流量与模型 HTTP 流量，900k 文本与图片的实际模型协议测量在 Astral Host 联合验收中单独进行。
2. 同一 Session 热续聊 20 次。接下来 8 次分别让第一轮模型调用暂时失败，按 1 ms 退避重试成功。关闭后从同一 Store 冷打开并关闭 10 次。
3. 以相同头节点创建 8 组分叉，每组包含 Shared 与 Detached。接着用 DeleteBranch 和 DeleteSession 分别删除两者。分叉耗时仅测 Store.Fork，子会话打开不在此项内。
4. 追加 80 批、每批 128 个小消息，共 10,240 个新节点。沿父链读取 256 个节点，重复 12 次，最后删除整个 Rollout 并验证 Session 不再可读。

## 结果

表内为墙钟时间的 p50 / p95，单位 ms，按所有同阶段样本取最近秩。每次调用计入等待数据库响应的时间，不包括前后 GC、指标采样与生成报表。

| 场景 | 次数 | 基线 SQLite | 候选 SQLite | PostgreSQL |
| --- | ---: | ---: | ---: | ---: |
| 含图输入 | 5 | 135.50 / 221.34 | 134.35 / 140.45 | 136.40 / 136.91 |
| 热续聊 | 100 | 2.94 / 4.40 | 2.93 / 4.24 | 2.51 / 3.90 |
| 失败重试 | 40 | 4.78 / 6.07 | 4.76 / 7.73 | 4.22 / 4.98 |
| 冷开与关闭 | 50 | 13.80 / 18.96 | 14.24 / 16.00 | 14.03 / 30.02 |
| 创建一组分叉 | 40 | 28.68 / 36.72 | 28.36 / 31.16 | 2.82 / 4.75 |
| 删除一组分叉 | 40 | 3.44 / 4.93 | 3.40 / 3.87 | 1.50 / 3.07 |
| 追加 128 个节点 | 400 | 6.47 / 9.57 | 6.34 / 9.28 | 5.56 / 7.07 |
| 读取 256 个祖先 | 60 | 3.19 / 3.68 | 3.15 / 5.24 | 3.01 / 3.85 |
| 删除整个 Rollout | 5 | 90.16 / 91.55 | 91.01 / 100.36 | 7.87 / 11.45 |

### 尾延迟复验

第一批有其他工作树的测试同时运行。等它们结束后，用同一组二进制和数据库实例再做 5 轮正反交替测量。[第二批分阶段数据](2026-12-27-store-postgres-repeat.tsv) 独立列出，保留第一批的慢样本。

- 第二批 SQLite 重试 p95 从基线 5.02 ms 到候选 4.91 ms，祖先页从 3.93 ms 到 3.17 ms，第一批这两项的差异未复现。两轮删枝 p95 均未高于基线。修改共享代码后，`go tool nm -size` 显示 90 个 SQLite 符号中仅 `DeleteBranch` 和 `validateBranchReferences` 的大小改变。
- 第二批 SQLite 的首条含图输入 p95 是 133.16 / 149.15 ms，第一批则是 221.34 / 140.45 ms。这一项每批每组仅 5 个样本，p95 实际为最大值，无法据此判断稳定差异。
- PostgreSQL 冷开 p50 / p95 复验为 13.42 / 21.31 ms，候选 SQLite 为 13.25 / 13.84 ms。两批 PostgreSQL 的慢样本分别集中在第 3 和第 1 个进程，其他 8 个进程中所有冷开均在 16 ms 内。慢样本均为 7 次往返，与普通的第 2 至第 10 次冷开一致。没有额外进程磁盘读取记录。
- 为分离数据库等待和客户端 CPU 开销，另外连续冷开 200 次，期间不强制 GC。墙钟 2.85 s，应用侧 CPU 采样 2.40 s。`decodeRecord` 累计占 71.25%，其中恢复大字段的 `decode12` 累计占 43.75%，主要来自 JSON 编解码。这个 profile 能定位通常的 CPU 开销，无法确定前两批个别慢样本的原因。没有为降低冷开时延引入跨请求缓存。

### 归因和修正

- PostgreSQL 首版在小表上缓存的计划对增长后的祖先链重复扫描。用 `auto_explain` 查看实际运行计划，看到 `Materialize` 在 256 次循环中平均输出 10,170 行，单条查询约 170 ms。事后单独执行 EXPLAIN 得到的是全新的计划，无法复现缓存状态。用带 `LIMIT 1` 的 LATERAL 查询约束每次主键查找后，整页 p50 降到 3.01 ms。Detached 复制的递归查找也采用此限制。
- 抽取删枝引用遍历时，首版多分配约 12 KiB / 组。打开分配 profile 后，8 组删除在 `references.projection`、`references.entry` 和 `AttemptLinks` 分别分配 52.88、26.62 和 14.50 KiB。去掉间接变参调用后，这三处从 profile 消失。最终每组 SQLite 删除平均分配 885,529 B，基线为 885,544 B。
- PostgreSQL 的批量提交平均为 5 次请求应答，客户端分配 1.86 MiB / 批，基线 SQLite 为 1.41 MiB / 批。pgx 要保留一批语句及参数直至发送完毕。应用与数据库分别消耗 2.58 和 3.22 ms CPU / 批。该实现没有引入跨事务的正文缓存。

### 内存、磁盘和往返

- 热续聊每次平均分配 1,565,733 B、1,565,629 B、1,586,404 B，顺序为基线 SQLite、候选 SQLite、PostgreSQL。三组进程峰值 RSS 分别为 39.95、39.88、36.20 MiB，另测得 PostgreSQL 客户端后端进程最大采样 RSS 为 43.50 MiB，含共享页。热续聊结束的 GC 后活跃堆分别为 3.09、3.08、3.18 MiB，追加 10,240 个节点后分别为 2.63、2.63、2.71 MiB。
- 热续聊平均发送 15,257 B、接收 5,421 B，共 32 次客户端请求应答。冷开平均接收 526,308 B。每组分叉平均接收 1,620 B。上述往返按同一套接字发生响应后下一次发送计算，并合并同一批连续写入。这个结果不能直接推算跨区延迟，本机测量未模拟公网 RTT。
- PostgreSQL 初始两份大字段对应四个持久引用，热续聊和重试后仍为 2 / 4。8 组分叉后是 2 / 20，删除子分支后恢复至 2 / 4。整个 Rollout 删除后降为 0 / 0。此时表、TOAST 和索引仍占 18.61 MiB，累计生成 WAL 21.92 MiB。两组 SQLite 的主文件均为 10.48 MiB，WAL 文件当时均为 8.54 MiB。SQLite WAL 文件占用与 PG 累计生成量口径不同。
- `read_B/write_B` 和 `pg_read_B/pg_write_B` 是 macOS `proc_pid_rusage` 在计时窗口内归因到进程的磁盘读写增量，按各阶段每个试验累计后取均值。PG 整合本次连接的后端、background writer、WAL writer 和 checkpointer 四个进程。异步写回可能发生在采样窗口外。表中应用 CPU 和 PG CPU 是每次调用均值，RSS 为进程高水位，PG RSS 为每次操作后采样最大值。活跃堆是阶段末两次 GC 后的中位数，存储及引用数取阶段末中位数。计量查询使用同一套接字，位于业务操作采样窗口之外。

## 复现

在同一台 Mac 上检出两个版本，`BASE` 指向改前工作树，当前目录使用包含测量脚本的候选版本。下面的 PostgreSQL 地址只用于临时性能集群。测试会自动创建和删除自己的 schema。若 SDK 版本与本地链接器不匹配，需按实际安装设置 `SDKROOT`。本次使用 Command Line Tools 的 MacOSX26.sdk。

```sh
export GOWORK=off GOMAXPROCS=8 GOGC=100
export SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.sdk
export SRC="$PWD/store/postgres/testdata/measure"
export OUT="$(mktemp -d)"
initdb --auth=trust --locale=C --encoding=UTF8 -D "$OUT/data"
pg_ctl -D "$OUT/data" -l "$OUT/server.log" \
  -o "-k $OUT -p 54745 -c listen_addresses='' -c track_io_timing=on" start
export ASTRAL_TEST_POSTGRES="host=$OUT port=54745 dbname=postgres sslmode=disable"
(cd "$BASE" && go build -o "$OUT/ref" "$SRC/main.go")
go build -o "$OUT/now" "$SRC/main.go"
go build -o "$OUT/pg" "$SRC/main.go" "$SRC/postgres.go"
for t in 1 2 3 4 5; do
  set -- ref now pg
  if [ $((t % 2)) -eq 0 ]; then set -- pg now ref; fi
  for b in "$@"; do "$OUT/$b" > "$OUT/final.$b$t"; done
done
python3 "$SRC/summary.py" "$OUT"
ASTRAL_STORE_ALLOC_PROFILE="$OUT/allocs" "$OUT/now" > "$OUT/profile.jsonl"
go tool pprof -alloc_space -top -nodefraction=0 "$OUT/now" "$OUT/allocs"
ASTRAL_STORE_COLD_PROFILE="$OUT/cold" "$OUT/pg" > "$OUT/cold.jsonl"
go tool pprof -top -cum "$OUT/pg" "$OUT/cold"
GOWORK=off go test -race -count=1 -timeout=5m ./...
pg_ctl -D "$OUT/data" stop
```

完整 race 测试使用独立功能测试库，包含真实 PostgreSQL 的并发首次提交、同版本冲突、同名空间重开、跨命名空间同 ID、最后引用回收和新写入竞争、共享分支删除，以及在输入、模型、工具与回执边界强杀子进程并重开的场景。计时中的 retry 仅测可恢复模型错误和自动重试。
