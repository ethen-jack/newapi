# 按用户限制渠道 RPM：实现方案

## 1. 需求

- 每个渠道可以设置**用户默认 RPM**：这个渠道对每个用户每分钟最多接受多少个请求。没有设置就不限。
- 每个渠道可以给**指定用户**单独设置 RPM，优先级高于这个渠道的用户默认 RPM。单独设置为 0 表示这个用户在这个渠道上不限（豁免默认值）。
- 查找顺序：指定用户的设置 → 渠道的用户默认 RPM → 不限。
- **上线时没有任何限制**：迁移只建表，不写入任何数据；所有渠道都要管理员手动配置。
- **超限直接返回 429**，不换到其他渠道，不重试。用户要更高的 RPM 需要向管理员申请调整。

## 2. 现状

现有代码里没有这个功能。现有的模型请求限流（`middleware/model-rate-limit.go`）按"用户"或"用户 + 分组"计数，在选渠道之前执行，那时还不知道请求会发往哪个渠道。所以渠道 RPM 必须在**最终确定渠道之后、发往上游之前**检查。

## 3. 口径

- 计的是发往这个渠道的次数。每次确定渠道就检查并记录一次，成功和失败都计。
- 重试时换了渠道，在新渠道上计一次；重试仍然打到同一个渠道（包括任务提交的 LockedChannel），也再计一次，因为上游确实又收到了请求。
- 60 秒滑动窗口：RPM=2 时，60 秒内最多 2 次。Redis 按毫秒；内存复用 `InMemoryRateLimiter`，按整秒，窗口边界可能早约 1 秒，接受这个误差，不改 `common/rate-limit.go`。
- 多 Key 渠道按整个渠道计数。
- 和现有模型请求限流相互独立，同时生效。
- 分组里有多个渠道提供同一模型时，只给其中一个渠道配置，分到其他渠道的请求不受限。要限制总量就给每个渠道都配置。管理界面上提示。

## 4. 后端

### 4.1 数据表 `user_channel_rate_limits`（主库）

新文件 `model/user_channel_rate_limit.go`：

```go
type UserChannelRateLimit struct {
    Id        int   `json:"id" gorm:"primaryKey"`
    ChannelId int   `json:"channel_id" gorm:"uniqueIndex:idx_ucrl_channel_user,priority:1"`
    UserId    int   `json:"user_id" gorm:"uniqueIndex:idx_ucrl_channel_user,priority:2"` // 0 = 渠道的用户默认 RPM
    Rpm       int   `json:"rpm"`                                                         // 0 = 不限
    UpdatedAt int64 `json:"updated_at"`                                                  // 代码里写 common.GetTimestamp()
}
```

- `model/main.go` 的 AutoMigrate 加入 `&UserChannelRateLimit{}`，只建表，不写数据。
- 行的含义：
  - 没有 `(channel, 0)` 行 = 这个渠道没有用户默认 RPM。不会存 `rpm=0` 的默认行。
  - `(channel, user, 0)` 行 = 这个用户豁免，必须存。
  - 一个渠道没有任何行 = 完全不限。
- `DeleteChannelByStatus` / `DeleteDisabledChannel` 在一个事务里先取出渠道 ID、删 RPM 行、再按这批 ID 删渠道，提交后刷新缓存和通知。
- 删除级联：`Channel.Delete()`（`model/channel.go:687`）、`BatchDeleteChannels`（540）、`DeleteChannelByStatus` / `DeleteDisabledChannel`（1087、1092）都要删除对应渠道的行，然后刷新缓存。用户硬删除（`model/user.go` 的 `HardDelete`）删除该用户的行；软删除保留，恢复后继续生效。复制渠道不复制 RPM 配置。

### 4.2 配置缓存

请求路径上不查库。

- 包级 `map[int]map[int]int`（channelId → userId → rpm）+ `sync.RWMutex`。
- 查找必须用 comma-ok 区分"没配置"和"配置为 0"：

```go
func GetUserChannelRpm(channelId, userId int) (rpm int, limited bool) {
    users, ok := cache[channelId]
    if !ok { return 0, false }
    if rpm, ok := users[userId]; ok { return rpm, rpm > 0 }   // 指定用户，0 = 豁免
    if rpm, ok := users[0]; ok { return rpm, rpm > 0 }        // 渠道的用户默认 RPM
    return 0, false
}
```

- `ReloadUserChannelRateLimitCache()`：启动时调用；管理员保存或渠道被删除后，本节点立即调用。
- 多节点同步：新增 sync topic `SyncTopicUserChannelRateLimits`，保存后 `BumpSyncTopic`，在 `main.go` 里**无条件** `RegisterSyncTopic` 并调用 reload。不能挂在 `SyncTopicChannels` 上，因为那个 topic 只在 `MemoryCacheEnabled || IsMasterNode` 时注册（`main.go:122-128`），关了内存缓存的节点永远不会刷新。其他节点的延迟是秒级。

### 4.3 计数器

新文件 `service/user_channel_rate_limit.go`：

```go
// AdmitUserChannel 检查并记录一次请求。未配置限制时直接放行。
func AdmitUserChannel(c *gin.Context, channelId int) *types.NewAPIError
```

- 用户 ID 取 `c.GetInt("id")`，为 0 时放行。
- 未配置或 rpm 为 0：放行，不计数。
- key：`ucrl:{channelId}:{userId}`。
- **Redis**：不能用 `common/limiter` 的令牌桶（`common/limiter/lua/rate_limit.lua` 每秒补 `rate` 个令牌，照抄 capacity=rpm×60 的写法时 RPM=2 在 60 秒内能过约 4 次），也不能用 `middleware/model-rate-limit.go:29-80` 的 list 写法（检查和记录分两步，并发会超发）。新增一个原子 Lua 滑动窗口脚本，按现有 limiter 的方式 embed 后执行：
  - ARGV：`now_ms`、`window_ms`（60000）、`rpm`、`member`。`member` 由 Go 传入（请求 ID + 尝试序号，或 uuid），脚本里不用 `math.random`，保证可复制。
  - 步骤：`ZREMRANGEBYSCORE key 0 now_ms-window_ms` → `ZCARD`；小于 rpm 时 `ZADD key now_ms member` 并 `PEXPIRE key window_ms`，返回 1；否则不写入，返回 0。
- **内存**：用本功能独立的 `common.InMemoryRateLimiter` 实例，不借用 `middleware` 的包级变量；`Init` 的过期时间不小于 60 秒，否则 key 在窗口结束前被清理，计数归零。调用 `Request(key, rpm, 60)`（`common/rate-limit.go:152`）。多节点下各自计数，管理界面上提示。
- **Redis 故障**：与现有模型限流一致，fail-closed，返回 500 `rate_limit_check_failed`（`ErrOptionWithSkipRetry()`），并记 `common.SysError`。只影响配置了限制的用户和渠道。
- 超限：返回 `types.NewErrorWithStatusCode(err, types.ErrorCodeUserChannelRateLimited, 429, types.ErrOptionWithSkipRetry())`。
- 调用方一律按返回错误自己的 `StatusCode` 和错误码返回：超限是 429 + `user_channel_rate_limited`，检查失败是 500 + `rate_limit_check_failed`。

### 4.4 挂载点

只在**最终确定渠道之后、`SetupContextForSelectedChannel` 之前**调用 `AdmitUserChannel`。不放进 `SelectChannelForRequest`：`RouteTaskPluginEndpoint`（`middleware/task_plugin.go:520-558`）会预先调用它选渠道并忽略错误，放在里面会多计一次，或在预选失败时丢掉 429。

| 位置 | 场景 | 超限处理 |
| --- | --- | --- |
| `middleware/distributor.go:100-134`，`channel != nil` 之后 | 首次选择，覆盖普通选择、pin、渠道亲和、复用 `RouteTaskPluginEndpoint` 预选的渠道（102-110 复用时不会再调用 `SelectChannelForRequest`） | `abortWithOpenAiMessage(c, apiErr.StatusCode, message, apiErr.GetErrorCode())`；插件路由由 `RespondTaskPluginError` 按插件协议返回 |
| `controller/relay.go:328` `getChannel`，`ChannelMeta != nil` 分支选出渠道之后 | 对话/生图等重试。`ChannelMeta == nil`（首次尝试复用 distributor 的渠道）不检查，避免重复计数 | 返回该 `NewAPIError`；`controller/relay.go:208-213` 遇到 `channelErr` 直接 `break`，不调用 `processChannelError`，不禁用渠道 |
| `controller/relay.go:676-691` 任务提交 | **每次尝试**都对即将使用的渠道检查，包括 LockedChannel 分支的 `retry == 0`：`ResolveOriginTask` / `ApplyChannelPin`（`relay/relay_task.go:102,189`）在循环前就设好 LockedChannel，可能和 distributor 计过的渠道不同。只有 `retry == 0` 且 `channel.Id == c.GetInt("channel_id")` 时跳过（distributor 已计）。`getChannel` 分支同上一行 | 超限直接 `break`，不进入 `decideTaskRetry`（它对 429 会重试，`controller/relay.go:1014`）。把 `TaskErrorWrapperLocal(..., "get_channel_failed", ...)` 改为 `service.TaskErrorFromAPIError(channelErr)` 保留错误码，并在调用点设 `taskErr.LocalError = true`。不改 `TaskErrorFromAPIError` 本身：它还被预扣费失败路径（`relay/relay_task.go:365`）使用 |
| `relay/responses_websocket.go:327` 首次 `response.create` | `GET /v1/responses` WebSocket 不经过 `Distribute`。在 `selectResponsesWSChannel`（1088）选出渠道之后、`SetupContextForSelectedChannel` 之前检查 | 返回带 `ErrOptionWithSkipRetry()` 的错误 |
| `relay/responses_websocket.go:302-323` 锁定连接的后续 `response.create` | `lockedChannelID != 0` 时不再选渠道，直接写上游。在 `restoreConnectionContext` 成功之后、`PrepareRequestBilling` 之前对 `s.lockedChannelID` 检查，每次 create 计一次 | 同上 |

### 4.5 错误返回

- 错误码 `ErrorCodeUserChannelRateLimited` 加在 `relaykit/types/error.go`，和 `ErrorCodeGetChannelFailed` 放在一起。
- 返回给 AI 客户端的文案走后端 i18n：`i18n/keys.go` 新增 key，en、zh-CN、zh-TW 三个 yaml 加译文，占位符 `{{.Max}}` 的写法对齐 `MsgRateLimitReached`。例如："请求过于频繁，当前每分钟最多 {{.Max}} 次，请稍后再试"。
- 文案不暴露渠道 ID 和名称。

### 4.6 管理接口

加在 `router/channel-router.go` 的 `channelPermissionRoutes`：

| 方法 | 路径 | 权限 | 说明 |
| --- | --- | --- | --- |
| GET | `/api/channel/:id/user_rate_limits` | `ChannelRead` | 返回 `{ "default_rpm": 30 或 null, "users": [{ "user_id", "username", "rpm" }] }` |
| PUT | `/api/channel/:id/user_rate_limits` | `ChannelWrite` | 整体替换，请求体同上 |

- `default_rpm`：`null` 或不传表示没有用户默认 RPM，不插 `user_id=0` 的行；1 到 1,000,000 时插入。不接受 0（前端提交时把 0 转成 `null`）。
- `users[].rpm`：0 到 1,000,000，0 表示豁免，要插入。
- 校验：渠道存在；`user_id` 大于 0 且去重；用户行存在（用 `Unscoped`，软删除的用户也算存在）。
- 软删除的用户：GET 照常返回，带 `deleted: true`，前端显示"已删除"标记；PUT 原样提交可以通过，这样保存其他改动不会误清它的配置。用户搜索本来就搜不到软删除用户，所以不会新加。
- 一个事务里删除这个渠道的所有行，再批量插入。`default_rpm` 为 null 且 `users` 为空时，结果就是清空这个渠道的配置。
- 保存后本节点 reload 缓存并 `BumpSyncTopic(SyncTopicUserChannelRateLimits)`。
- 审计：`recordManageAudit(c, "channel.user_rate_limits.update", ...)`（`controller/audit.go:144`），参数记渠道 ID、默认 RPM、用户数量。
- 错误信息用 `common.NewMessage` / `common.ApiErrorT` 的英文原文，加进前端 7 个语言文件。

## 5. 前端

开始前读 `web/AGENTS.md` 和项目的 `shadcn-ui` skill。

- 新建 `web/src/features/channels/components/drawers/sections/channel-user-rpm-section.tsx`，和 basic、models 等 section 并列，在 `sections/index.ts` 导出并挂进渠道编辑抽屉。新建渠道（还没有 ID）时这一节显示"保存渠道后再配置"。
- 这一节单独调用 GET/PUT，有自己的保存按钮，不混进渠道本身的保存请求。
- 用户默认 RPM：`NumericSpinnerInput`（`web/src/features/channels/components/numeric-spinner-input.tsx`），min=0，**0 表示不限**，提交时把 0 转为 `null`。这个组件清空输入后会恢复旧值（96-108），所以不提供"留空 = 不限"。
- 指定用户列表：用户、RPM、删除按钮，可添加。项目里没有现成的用户选择器，组合 `searchUsers`（`web/src/features/users/api.ts:72`）和现有 `Combobox`（`web/src/components/ui/combobox.tsx`）实现。
- 提示文案：
  - 指定用户的设置优先于用户默认 RPM；指定用户设为 0 表示不限。
  - 超限直接返回 429，不会换到其他渠道。
  - 同一分组里多个渠道提供同一模型时，要限制总量需每个渠道都配置。
  - 未启用 Redis 时，多节点各自计数。
- 文案用 `t('English key')`，运行 `bun run i18n:sync`，补全 en、zh、zh-TW、fr、ru、ja、vi。

## 6. 验证

单元测试放在一个文件（`service/user_channel_rate_limit_test.go`），testify `require`/`assert`，不用 `sleep`：

- 查找：指定用户优先；指定用户为 0 时豁免默认值（默认 30 + 用户 0 → 不限）；只有默认值；都没有 → 不限；渠道没有任何行 → 不限。
- 计数：内存和 Redis 两种实现，RPM=1 和 RPM=2，同一时刻第 rpm+1 次被拒。窗口过后恢复只在 Redis 上测（miniredis `FastForward`）；`InMemoryRateLimiter.Request` 内部用 `time.Now()`，没有可注入时钟，内存实现不测恢复。Redis 故障返回 500 `rate_limit_check_failed`，不是 429。
- 挂载：复用 `RouteTaskPluginEndpoint` 预选渠道的请求只计 1 次；首次 `getChannel`（`ChannelMeta == nil`）不重复计；重试超限返回 429 且不调用 `processChannelError`；任务提交超限后错误码仍是 `user_channel_rate_limited`，直接结束不再重试，预扣费失败路径的行为不变；LockedChannel 在 retry=0 渠道和 distributor 不同时计一次，相同时不重复计，retry>0 再计；WebSocket 首次 create 和锁定连接的后续 create 超限都返回 429。
- 管理接口：`default_rpm=null` 不插默认行；用户 rpm=0 插入；整体替换会删除旧行；不存在的用户被拒。

数据库：新表和 AutoMigrate 在真实 SQLite、MySQL（≥5.7.8）、PostgreSQL（≥9.6）上验证：全新库、从最新发布版本升级、连续启动两次。记录版本、命令和结果；没跑的明确写没跑，不能声称已验证。

前端：`bun run build`、lint、i18n 检查。

## 7. 改动清单

| 文件 | 改动 |
| --- | --- |
| `model/user_channel_rate_limit.go` | 表、缓存、查找、整体替换、按渠道/用户删除 |
| `model/main.go` | AutoMigrate |
| `model/system_sync_task.go` | 新 sync topic |
| `model/channel.go` | 单删、批量删、按状态删时清理 |
| `model/user.go` | 硬删除时清理 |
| `main.go` | 启动加载缓存、注册 sync topic |
| `service/user_channel_rate_limit.go` | `AdmitUserChannel`、Redis 滑动窗口脚本 |
| `middleware/distributor.go` | 首次选择接入 |
| `controller/relay.go` | `getChannel` 重试接入；任务提交 LockedChannel 接入和错误码保留 |
| `relay/responses_websocket.go` | WebSocket 首次 create 和锁定连接后续 create 接入 |
| `relaykit/types/error.go` | 新错误码（改后在 `relaykit/` 里跑 `GOWORK=off go build ./...`） |
| `i18n/keys.go`、`i18n/locales/*.yaml` | 后端提示文案 |
| `controller/channel_user_rate_limit.go` | GET/PUT |
| `router/channel-router.go` | 路由和权限 |
| `web/src/features/channels/...` | 新 section、API、类型 |
| `web/src/i18n/locales/*.json` | 7 个语言文件 |

## 8. 不在本次范围内

- 每日/每小时上限、TPM。
- 按用户组设置渠道 RPM。
- 用户自己查看剩余额度。
- 限流命中次数统计。
