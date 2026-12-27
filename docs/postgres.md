# PostgreSQL 持久存储

`store/postgres` 使用共享表和宿主提供的 pgx v5 标准库连接池。当前 Core 逻辑格式为 11，PostgreSQL 物理格式为 2，CI 使用 PostgreSQL 17。SQLite 的物理格式、已发布迁移和运行路径独立。

## 部署与运行

在部署阶段用建表账号调用一次 `postgres.Initialize(ctx, adminPool)`。它串行安装固定的 `astral_core` schema，表、索引、行安全策略和版本标记在同一事务中提交。重复调用检查现有格式。发现此前 PR 试验版的独立命名空间 schema 时，初始化会拒绝继续。没有针对未发布布局的自动转换，请先确认数据归属，并保留旧库备份。

应用运行时使用独立的普通角色。下面假设 `agent_runtime` 已存在，只供受信任的服务使用。该角色不应拥有表、超级用户权限、`BYPASSRLS` 或修改策略的权限。

```sql
GRANT USAGE ON SCHEMA astral_core TO agent_runtime;
GRANT SELECT ON astral_core.format TO agent_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON
  astral_core.rollouts, astral_core.sessions, astral_core.entries,
  astral_core.receipts, astral_core.attempts, astral_core.inputs,
  astral_core.pending, astral_core.payloads TO agent_runtime;
```

```go
import (
    "context"
    "database/sql"

    _ "github.com/jackc/pgx/v5/stdlib"
    "github.com/oines/astral-core/store/postgres"
)

func openHistory(ctx context.Context, pool *sql.DB, namespace string) (*postgres.Store, error) {
    return postgres.Open(ctx, pool, namespace)
}
```

进程启动时用 `sql.Open("pgx", dsn)` 建池。宿主先鉴权，再选择稳定、非空的 UTF-8 命名空间，禁止 NUL 字符。命名空间区分大小写，保留前后空白。Open 只读取格式标记并绑定作用域，不新建表，也不长期占用连接。把返回值交给 `core.Config.Store`。不同 Store 可以共享同一个连接池。避免在已经持有数据库连接的事务内调用需要再次借连接的操作。

## 隔离与所有权

每张数据表都按命名空间分隔主键、唯一约束和外键。SQL 显式限定作用域，事务通过 `set_config(..., true)` 只在当前事务设置作用域。每张数据表还启用并强制执行 [PostgreSQL 行级安全策略](https://www.postgresql.org/docs/17/ddl-rowsecurity.html)，作用域缺失时，普通应用角色看不到数据。应用角色本身可以调用 `set_config`，因此宿主仍须授权每次命名空间选择，避免把数据库连接或任意 SQL 能力交给终端用户。

宿主保持同一 Session 的唯一活动执行者。Store 的 CAS 可以拒绝冲突写入，无法撤销已经发生的外部动作。先停止并关闭 Session，再关闭 Store。Store 关闭后拒绝新事务，不删除数据，不等待或取消已在执行的事务。最后由连接池所有者关闭连接池。

`postgres.DeleteNamespace(ctx, pool, namespace)` 原子删除一个命名空间下的全部 Core 记录及正文，可以重试。调用前须停止该命名空间的全部使用者并阻止重新打开。授权、删除意图、其他业务数据和文件由宿主处理。

## 事务与恢复

正常提交锁定一条 Rollout 记录，再用 READ COMMITTED 下的下一条语句读取当前状态与回执。两条语句在同一网络批次内执行。匹配的回执直接返回，其他提交经过版本检查、状态转换和依赖校验。新增记录、队列、Attempt、状态、引用计数和回执在同一事务内提交。提交响应丢失时通过 `LookupCommit` 核对原提交，详见 [Store 契约](contracts.md#store历史与-fork)。

读取使用 REPEATABLE READ。分页同时限制记录数和还原后的逻辑字节数。先选页，再按页内去重后的哈希批量取正文。热会话复用 Core 在内存中保留的有效窗口。冷开或重建请求时按需加载有效窗口。

`SessionMetadataReader` 是可选的批量目录查询。给 `ReadSessionMetadata` 传入一页 Session ID，可在一个快照中取得版本、头节点时间、模型选择、末次运行以及是否有待审批或未解决的工具。结果不含消息、系统提示词和工具定义。不存在的 ID 不出现在结果里，单条元数据损坏通过该条的 Err 报告。实时运行状态仍需查看活动 Session。

Shared Fork 共享历史。Detached Fork 在事务内沿父链复制节点，不把整条历史发回应用。两种操作都持有源 Rollout 锁，长分支复制可能使同一 Rollout 的其他写入等待。删枝复用其他后端的依赖检查，持久化各节点和 Attempt 的依赖 ID，避免反序列化所有存活正文。

## 正文与空间

每个命名空间内的 Entry、Projection、Session 状态和 Attempt 可以引用同一份大字段正文。目录投影借用同一行已有的引用。写入仅传送缺失的正文，核对受影响的哈希并按固定顺序锁定。最后一个引用的删除和新引用的添加在事务内协调。读取时重新验证正文，缺失或损坏返回 `ErrCorrupt`。删除后数据库仍可能保留可复用的页，运维统计应区分有效正文、关系文件占用、WAL 和设备实际写入。

字段选择与编码规则来自已经发布的 SQLite 步骤 12。运行 `go generate ./store/postgres` 可从冻结的 Go 源生成纯编码代码，测试会逐字核对来源和生成文件。PostgreSQL 后端无需导入 SQLite 驱动。

## 验证

为测试准备独立空库。测试使用唯一命名空间并在结束后按命名空间清理，共享表会保留。带故障注入的子进程与父进程共享一个测试命名空间。CI 在一次性实例中创建临时普通角色，验证无 DDL 和无 RLS 豁免的应用用户。不要使用生产数据库。

```sh
export GOWORK=off
export ASTRAL_TEST_POSTGRES='postgres://localhost:5432/coretest?sslmode=disable'
go test -race -count=1 -timeout=5m ./store/postgres ./tests/integration
```

不设置 `ASTRAL_TEST_POSTGRES` 时，仍可运行 Memory、SQLite 和编码来源检查。当前存储的开销和复现步骤见 [共享表实测](benchmarks/2026-12-28-store-shared-postgres.md)。
