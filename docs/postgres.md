# PostgreSQL 持久存储

`store/postgres` 与 SQLite 共用 Core 逻辑格式 11。宿主提供由 pgx v5 标准库驱动创建的 `*sql.DB`，可以让多个 Store 复用同一连接池。当前物理版本为 1，CI 使用 PostgreSQL 17。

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

// 进程启动时用 sql.Open("pgx", dsn) 建池。
// 把 openHistory 的返回值交给 core.Config.Store。
```

### 归属与关闭

- 宿主通过认证和授权确定命名空间，给同一份数据使用相同的非空字符串。数据库角色需要有建 schema 的权限。Open 根据命名空间的 SHA-256 前 24 个字节生成固定长度的 schema 名，用事务级 advisory lock 串行初始化同名空间。首次创建表、索引、标记一起提交。再次打开校验逻辑和物理版本。SQLite 的 schema、迁移账本、离线转换保持独立。
- 每个事务仅在本事务内设置搜索路径。名称相同的 Session、Rollout、Entry、Attempt 和回执可存在于不同命名空间。共享数据库角色通常可以访问它创建的所有 schema，所以调用方仍须自行鉴权。用 `store.Schema()` 确认监控对象。
- 宿主保持同一 Session 的唯一活动执行者，先停止并关闭 Session，再关闭 Store。Store 关闭后拒绝新事务，不删除数据，不等待或取消已在执行的事务。连接池由其所有者最后关闭。

### 事务与恢复

常规提交锁定一条 Rollout 记录。共享分支用它分配顺序号，不同分支各有自己的 Session 版本。写事务使用 READ COMMITTED，在锁定后用下一条语句重新读取版本、状态及原有回执。没有匹配回执才执行版本检查与状态转换。数据库收到一批新增记录、队列变更、Attempt 更新、状态和回执，全部成功后才提交。Core 遇到响应丢失时通过 `LookupCommit` 核对原提交。冲突和进程外部副作用的规则见 [Store 契约](contracts.md#store历史与-fork)。

读取使用同一 REPEATABLE READ 快照。分页同时限制记录数和还原后的逻辑字节数，先选页，再按整页去重后的 hash 集合批量取正文。路径游标指向下一个祖先，顺序游标按 Rollout Sequence 前进，Attempt 游标按创建时的 Session Version 前进。热会话复用 Core 在内存中保留的有效窗口。打开冷会话和重建历史请求仍需从数据库加载所需窗口。

Detached Fork 在单个事务里由 PostgreSQL 沿父链复制指定节点及祖先，查询不把这些正文发回宿主。Shared Fork 只追加创建记录。两种操作都持有源 Rollout 锁，长分支复制可能使同一 Rollout 的其他写入等待。不同 Rollout 的并发写入只在共享正文等公共资源上协调。删枝使用与其他后端相同的依赖检查，持久化每个历史节点和 Attempt 的依赖 ID，避免为了检查引用而反序列化所有存活正文。

### 大字段和空间

正文按不可变字节去重。PostgreSQL 使用独立的表和引用计数，同一命名空间内的 Entry、Projection、Session 状态、Attempt 可以指向同一份正文。每次写入只核对发生变化的 hash，按固定顺序锁定已有正文。新的相同正文通过唯一约束与原子加计数合并。清理最后一个引用和添加新引用在同一事务规则下串行化。读取时重新验证正文，内容缺失或损坏返回 `ErrCorrupt`。删除无引用正文后 PostgreSQL 仍可能保留可复用的页，运维统计应区分有效正文、表与索引、WAL 和实际设备写入。

字段选择和编码规则取自已发布的 SQLite 步骤 12，不修改已有迁移。运行 `go generate ./store/postgres` 可从冻结的 Go 源生成纯编码代码。测试逐字核对来源和生成文件，PostgreSQL 后端无需导入 SQLite 驱动。

### 验证

为测试准备独立空库。测试会创建临时 schema，正常结束后删除。带有故障注入的子进程与父进程共享同一个测试命名空间。不要传入生产数据库地址。

```sh
export GOWORK=off
export ASTRAL_TEST_POSTGRES='postgres://localhost:5432/coretest?sslmode=disable'
go test -race -count=1 -timeout=5m ./store/postgres ./tests/integration
```

不设置 `ASTRAL_TEST_POSTGRES` 时，仍可运行 Memory、SQLite 和编码来源检查。网络和磁盘测量见 [存储实测记录](benchmarks/2026-12-27-store-postgres.md)。
