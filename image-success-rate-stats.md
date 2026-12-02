# 生图成功率统计：实现方案

## 1. 现状

现有代码里没有这个功能。和它相关的现有能力如下，没有一个能直接按"用户 + 分钟级时间 + 状态码"统计生图请求：

| 现有能力 | 位置 | 缺的部分 |
| --- | --- | --- |
| 模型广场性能指标（成功率） | `pkg/perf_metrics/`、表 `perf_metrics` | 只按 `model_name + group + 小时桶` 聚合，只区分成功/失败，没有用户维度和状态码 |
| 日志统计 `/api/log/stat` | `controller/log.go:203`、`model.SumUsedQuota` | 只返回 quota、rpm、tpm，只统计消费日志 |
| 使用日志列表 `/api/log/` | `model.LogFilter` | 能按时间（秒）、用户名、模型筛选，但只能分页列出，不能聚合，也不能按请求路径筛选 |
| 错误日志（type=5） | `service.RecordRelayErrorLog` | `other` JSON 里有 `status_code`、`request_path`，但有下面几个问题 |

用现有日志表直接算成功率不可靠：

1. 错误日志默认关闭，要设置 `ERROR_LOG_ENABLED=true` 才写（`common/init.go:208`）。
2. 每次渠道重试失败都会写一条错误日志（`controller/relay.go` 重试循环里的 `processChannelError`），同一个请求会出现多条，要按 `request_id` 去重。
3. 中间件里直接 abort 的请求不写错误日志：鉴权 401、`ModelRequestRateLimit` 429、`Distribute` 里的 400/403/503（`middleware/utils.go:14` `abortWithOpenAiMessage`）、额度预扣失败 403（带 `ErrOptionWithNoRecordErrorLog`）。
4. 请求路径只存在 `logs.other` 这个 TEXT 列的 JSON 里，没有独立列。在 SQLite、MySQL、PostgreSQL、ClickHouse 上按 JSON 字段筛选和分组没有统一写法，也用不上索引。

## 2. 方案选择

| 方案 | 做法 | 优点 | 缺点 |
| --- | --- | --- | --- |
| A. 查询时扫日志 | 读 type=2/5 日志，在 Go 里解析 `other`，按 `request_id` 去重 | 不加表，历史数据可用 | 依赖 `ERROR_LOG_ENABLED`；漏掉中间件错误；大时间范围要扫大量行 |
| **B. 请求边界计数（推荐）** | 在生图路由上加一个中间件，请求结束后按最终返回给客户端的 HTTP 状态码计数，按分钟桶写入新表 | 每个请求只计一次；覆盖中间件错误；不依赖错误日志开关；查询只做 `SUM ... GROUP BY` | 只统计上线之后的数据 |

推荐 B。上线前的历史数据用第 6 节的临时 SQL 估算。

## 3. 统计口径

- **生图请求**：`POST /v1/images/generations` 和 `POST /v1/images/edits`。走对话接口出图的模型（例如通过 `/v1/chat/completions` 调用的图像模型）不算在内，如需要，后续可加"按模型名单统计"。
- **一个请求计一次**：不管内部重试了几个渠道，只记最终返回给客户端的状态码。
- **成功**：最终 HTTP 状态码为 2xx。
- **状态码**：取 `c.Writer.Status()`，即渠道 `status_code_mapping` 改写之后、客户端实际收到的状态码。只有 `c.Writer.Written()` 为 true 时这个值才可信：Gin 1.9.1 未写响应时 `Status()` 默认返回 200（`gin@v1.9.1/response_writer.go:16,61,95`）。
- **成功**只认 `Written() && 2xx`。
- **客户端断开**：请求上下文为 `context.Canceled` 时统一记为 `499`，不计入失败，展示时单列。两条路径的表现不同，都要归到 499：
  - 插件图像协议在客户端断开后直接 `return`，不写响应（`controller/plugin_protocol_image.go:83-87,104-108`）。
  - 原生路径 `adaptor.DoRequest` 因取消失败时变成 500 并写出 JSON（`relay/image_handler.go:198-201`），此时 `Written()` 为 true。
  - 已经写出 2xx 的（例如流式已发响应头）仍记 200。
- **未写响应且未取消**：不应出现。出现时记为 `0`（"未知"），单列展示，不算成功。
- **流式出图**（`stream=true` 的 partial images）：响应头已发 200 后流内报错时，HTTP 状态码仍是 200。第一版按 200 计，文档和页面上注明；需要时第二版再读取 `relaycommon.StreamStatus` 细分。
- **鉴权失败的归属**：`TokenAuth` 在 token 过期或额度耗尽时，`ValidateUserToken` 返回 token 和错误，中间件先 `c.Set("id", token.UserId)` 再返回 401（`model/token.go:229-250`，`middleware/auth.go:572-589`）；用户被封禁的 403 也已有 `id`，但 `WriteContext` 还没执行，`username` 为空（`middleware/auth.go:606-616`）。这类请求一律记 `user_id = 0`，不归到用户名下。判断方法：`userCache.WriteContext(c)` 执行后 `username` 才有值，统计时 `username == ""` 就记 `user_id = 0`。
- **时间精度**：按分钟桶聚合，`bucket_ts = created_at - created_at % 60`。筛选规则见 4.4。

## 4. 后端实现

### 4.1 数据表 `image_request_stats`（主库）

新文件 `model/image_request_stat.go`，参照 `model/perf_metric.go`：

```go
type ImageRequestStat struct {
    Id         int    `json:"id" gorm:"primaryKey"`
    BucketTs     int64  `json:"bucket_ts" gorm:"uniqueIndex:idx_img_stat_bucket_user_model_code,priority:1"`
    UserId       int    `json:"user_id" gorm:"uniqueIndex:idx_img_stat_bucket_user_model_code,priority:2"`
    ModelName    string `json:"model_name" gorm:"size:128;uniqueIndex:idx_img_stat_bucket_user_model_code,priority:3;default:''"`
    StatusCode   int    `json:"status_code" gorm:"uniqueIndex:idx_img_stat_bucket_user_model_code,priority:4"`
    RequestCount int64  `json:"request_count" gorm:"default:0"`
}

func (ImageRequestStat) TableName() string { return "image_request_stats" }
```

- 在 `model/main.go` 的 AutoMigrate 列表（`&PerfMetric{}` 附近）加入 `&ImageRequestStat{}`。
- 放主库 `DB`，不放 `LOG_DB`：日志库可能是 ClickHouse，不支持这里需要的 `ON CONFLICT` 累加。`perf_metrics` 也是同样的做法。
- 写入用 `clause.OnConflict{Columns: bucket_ts,user_id,model_name,status_code, DoUpdates: request_count = image_request_stats.request_count + ?}`，表名限定的写法与 `UpsertPerfMetric`（`model/perf_metric.go:33-49`）一致，三种数据库都支持。
- 计数列叫 `request_count`，不叫 `count`：`count` 是 SQL 函数名，`Select("SUM(count)")` 这类字符串 GORM 不会加引号，三库写法不统一。
- 不建额外索引：唯一索引以 `bucket_ts` 打头，按时间范围查询已能用上。
- 不存用户名。按用户名筛选时先查 `users` 表拿到 `id`，再按 `user_id` 筛选；用户改名也不影响历史数据。
- 未通过鉴权的请求 `user_id = 0`（口径见第 3 节）。

### 4.2 内存计数与定时落库

新包 `pkg/image_stats/`，内存结构参考 `pkg/perf_metrics/metrics.go`，但不复用它的配置和 flush 循环：perf_metrics 默认 5 分钟落库、可被关闭、默认小时桶（`setting/perf_metrics_setting/config.go:12-17`，`pkg/perf_metrics/flush.go:12-20`），都不符合分钟级统计的需要。

- `sync.Map`，key 为 `{bucketTs, userId, modelName, statusCode}`，value 为 `*atomic.Int64`。
- `Record(userId, model, status)`：取当前分钟桶，原子加一。
- 独立的 `time.Ticker`，固定每分钟一次，把已结束的桶（`bucketTs < 当前分钟`）写入数据库；写失败时把计数加回内存，下次重试。不读 `perf_metrics_setting`。
- 查询只读数据库，所以**当前这一分钟（以及多实例下还没落库的内存计数）不在结果里**，最多滞后约 2 分钟。页面上注明。需要看实时数据时，第二版可以像 perf_metrics 那样用 Redis `HINCRBY` 合并当前桶。
- 进程退出时不保证落库最后一分钟的数据，文档注明。
- 在 `main.go` 里调用 `imagestats.Init()`（与 `perfmetrics.Init()` 同一处）。
- 清理：按保留天数（新配置，默认 30 天）定期执行 `DELETE FROM image_request_stats WHERE bucket_ts < ?`。

多实例部署时每个实例各自累加，`ON CONFLICT` 累加保证同一桶的结果正确合并。

### 4.3 统计中间件

新文件 `middleware/image_request_stats.go`：

```go
func ImageRequestStats() gin.HandlerFunc {
    return func(c *gin.Context) {
        c.Next()

        status := 0 // 未写响应且未取消：未知
        written := c.Writer.Written()
        if written {
            status = c.Writer.Status()
        }
        canceled := errors.Is(c.Request.Context().Err(), context.Canceled)
        if canceled && (!written || status < 200 || status >= 300) {
            status = 499
        }

        userId := c.GetInt("id")
        if c.GetString("username") == "" {
            userId = 0 // 鉴权未完成（401、封禁 403 等），不归到用户
        }
        imagestats.Record(userId, c.GetString("original_model"), status)
    }
}
```

挂载位置：`router/task-plugin-protocol-router.go:37-44` 的 `case "openai_image.generate", "openai_image.edit":`，必须是第一个调用 `c.Next()` 包住整条链的中间件，即 `RouteTag("relay")` 之后、**`SystemPerformanceCheck()` 之前**：

```go
middleware.RouteTag("relay"), middleware.ImageRequestStats(), middleware.SystemPerformanceCheck(), middleware.TokenAuth(), ...
```

原因：`SystemPerformanceCheck` 过载时返回 503 并 `Abort()`，不调用 `c.Next()`（`middleware/performance.go:14-36`）；`TokenAuth` 失败同样不调用。统计中间件挂在它们后面就统计不到这些错误。

这样：

- 系统过载 503、鉴权失败、限流、分发失败、参数错误、上游错误、插件图像协议（`serveTaskPluginImageProtocol`）的结果都在 `c.Next()` 之后被计数。插件路径和未认领时回落的 `Relay` 共用同一个 gin writer。
- `id`、`username`、`original_model` 在 `TokenAuth` / `Distribute` 执行后才有值，读取发生在 `c.Next()` 返回之后，所以能拿到。分发前就失败的请求 `original_model` 为空，按空模型名计数。

不在 `controller.Relay` 里计数的原因：中间件 abort 的请求到不了 `Relay`，插件图像协议也不走 `Relay`。

### 4.4 查询接口

路由：`router/api-router.go` 的 `logRoute` 里新增

```go
logRoute.GET("/image_stat", middleware.AdminAuth(), controller.GetImageRequestStats)
```

参数：

| 参数 | 说明 |
| --- | --- |
| `start_timestamp` / `end_timestamp` | 秒级时间戳，必填，范围上限 31 天。服务端都向下取整到分钟，查询 `bucket_ts >= start AND bucket_ts <= end`，即**开始和结束所在的整分钟都包含在内**：选 12:00–12:30 统计的是 12:00:00 到 12:30:59 |
| `username` | 可选，精确匹配。仓库里没有现成的按用户名查用户函数，在 controller 里用 `DB.Model(&User{}).Where("username = ?", name).Pluck("id", &ids)` 查；查不到时返回全 0 结果，不报错 |
| `model_name` | 可选，精确匹配 |
| `interval` | 可选，`minute` / `hour` / `day`，返回时间序列时用；不传则只返回汇总 |

查询（GORM，三库通用）：

```go
DB.Model(&ImageRequestStat{}).
    Select("status_code, SUM(request_count) AS request_count").
    Where("bucket_ts >= ? AND bucket_ts <= ?", start, end).
    // 可选: Where("user_id = ?", uid) / Where("model_name = ?", m)
    Group("status_code").
    Scan(&rows)
```

时间序列在 Go 里按 `bucket_ts / intervalSeconds` 二次聚合，不用数据库方言的时间函数。

返回：

```json
{
  "success": true,
  "data": {
    "total": 1200,
    "success": 1104,
    "success_rate": 0.92,
    "client_canceled": 6,
    "status_codes": [
      { "status_code": 200, "request_count": 1104, "ratio": 0.92 },
      { "status_code": 400, "request_count": 51, "ratio": 0.0425 },
      { "status_code": 502, "request_count": 30, "ratio": 0.025 },
      { "status_code": 429, "request_count": 9, "ratio": 0.0075 }
    ],
    "series": [
      { "bucket_ts": 1767225600, "total": 40, "success": 37, "status_codes": { "200": 37, "400": 2, "502": 1 } }
    ]
  }
}
```

`status_codes` 在 Go 里按 `request_count` 降序排序。`ratio = request_count / total`，`total` 含 499 和 0；如果想把客户端断开排除在分母外，在接口里加 `exclude_canceled=true` 参数。

错误信息用 `common.NewMessage` 的英文原文，并加进前端 7 个语言文件。

## 5. 前端实现

开始前按 `AGENTS.md` 先读 `web/AGENTS.md` 和项目的 `shadcn-ui` skill，复用现有组件。

- 位置：在使用日志页新增一个 section（`web/src/features/usage-logs/section-registry.tsx` 加 `image-stats`），仅管理员可见。不要放进现有的 `drawing` section，那是 Midjourney 任务日志，不是 `/v1/images/*`。
- 筛选栏：复用 `usage-logs/components/logs-filter-toolbar.tsx` 里的 `LogsFilterToolbar` / `LogsFilterInput` 和 `compact-date-time-range-picker.tsx`。这个 picker 是秒级 `datetime-local`，不会按分钟取整；取整由服务端完成（见 4.4），页面上提示"包含结束分钟"。`common-logs-filter-bar.tsx` 和 `common-logs-stats.tsx` 绑定了日志列表的路由和 API，只参考写法，不直接复用，新组件自己调用 `/api/log/image_stat`。
- 汇总卡片：总请求数、成功率、失败数、客户端断开数。
- 状态码分布：表格（状态码、次数、占比）+ 条形图。图表用 `@visactor/react-vchart`，主题沿用 dashboard 图表的 `useChartTheme` / `VCHART_OPTION`（参考 `web/src/features/dashboard/components/flow/flow-charts.tsx`），不要直接引用 dashboard 的业务图组件。
- 页面注明：数据约有 2 分钟延迟；流式出图在返回 200 后流内失败的仍算成功。
- 趋势图：按所选粒度显示成功率折线和各状态码堆叠柱。
- 数字和百分比用 `@/lib/format`；日期格式化传入 `Intl` 前先经过 `toIntlLocale`。
- 所有文案用 `t('English key')`，执行 `bun run i18n:sync` 并补全 7 个语言文件。

## 6. 上线前的临时方案（查现有日志）

新功能只统计上线之后的数据。想先看 OVH 实例上的历史情况，可以直接查日志库。前提是 `ERROR_LOG_ENABLED=true` 已开启，结果会漏掉第 1 节第 3 条列出的中间件错误，所以只能作为参考。

MySQL：

```sql
SELECT
  CASE WHEN t.ok = 1 THEN 200 ELSE t.code END AS status_code,
  COUNT(*) AS cnt
FROM (
  SELECT request_id,
         MAX(type = 2) AS ok,
         MAX(CAST(JSON_UNQUOTE(JSON_EXTRACT(other, '$.status_code')) AS SIGNED)) AS code
  FROM logs
  WHERE created_at BETWEEN UNIX_TIMESTAMP('2026-01-01 10:00:00') AND UNIX_TIMESTAMP('2026-01-01 12:30:00')
    AND username = 'alice'
    AND type IN (2, 5)
    AND JSON_UNQUOTE(JSON_EXTRACT(other, '$.request_path')) IN ('/v1/images/generations', '/v1/images/edits')
  GROUP BY request_id
) t
GROUP BY status_code
ORDER BY cnt DESC;
```

PostgreSQL：把 `JSON_UNQUOTE(JSON_EXTRACT(other, '$.x'))` 换成 `(other::json ->> 'x')`，`MAX(type = 2)` 换成 `BOOL_OR(type = 2)`，时间用 `EXTRACT(EPOCH FROM TIMESTAMP '...')`。

说明：这个结果只能当参考，不是客户端最终收到的状态码。
- 同一 `request_id` 只要有消费日志就算成功。插件路径在客户端断开后仍可能结算并写消费日志（`controller/plugin_protocol_image.go:83-87`），这里会算成成功，而新功能会记 499。
- 没有消费日志时取错误日志里的状态码。每次渠道重试失败都写一条错误日志（`controller/relay.go:258`，`service/relay_error.go:76-106`），各次状态码可能不同，`MAX` 只是近似，会偏大。

## 7. 验证

- 中间件单元测试（一个测试文件，gin `CreateTestContext`，testify `require`/`assert`）：
  - 写出 200、502、400 各计一次，状态码正确。
  - handler 不写响应、也未取消：记 0，不算成功。
  - 上下文取消且未写响应（插件路径）：记 499。
  - 上下文取消且写出 500（原生 `DoRequest` 取消）：记 499。
  - 上下文取消但已写出 200：记 200。
  - 设置了 `id` 但 `username` 为空的 401：记 `user_id = 0`。
  - 挂在 `SystemPerformanceCheck` 前面时，过载 503 能被计数。
  - 一个请求不管 handler 内部做了什么只计一次。
- 查询接口：按用户名、模型筛选；开始、结束分钟都包含在内；比例计算正确；用户名不存在返回全 0。
- 数据库：新表、upsert、AutoMigrate 必须在真实的 SQLite、MySQL（≥5.7.8）、PostgreSQL（≥9.6）上验证，`httptest` 单测不能代替：全新库启动、从最新发布版本升级、连续启动两次确认 AutoMigrate 不重复改表、并发累加计数正确。记录数据库版本、命令和结果。
- 前端：`bun run build`、lint、i18n 检查通过；手动在页面上选分钟级时间和用户名，对照接口返回核对。

## 8. 改动清单

| 文件 | 改动 |
| --- | --- |
| `model/image_request_stat.go` | 新表、upsert、查询、清理 |
| `model/main.go` | AutoMigrate 加新表 |
| `pkg/image_stats/` | 内存计数、定时落库 |
| `main.go` | 启动 flush 循环 |
| `middleware/image_request_stats.go` | 统计中间件 |
| `router/task-plugin-protocol-router.go` | 生图路由挂中间件 |
| `controller/log.go`（或新 controller 文件） | `GetImageRequestStats` |
| `router/api-router.go` | 新路由 |
| `web/src/features/usage-logs/...` | 新 section、页面、API、类型 |
| `web/src/i18n/locales/*.json` | 7 个语言文件 |
